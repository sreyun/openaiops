package main

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GPU 长窗口曲线的「峰值保留」采样。
//
// 主机曲线的 query_range 用的是裸选择器：每个 step 只取该时刻回看窗口里的**最后一个**
// 样本。7 天窗口的 step 是 1260s、30 天是 3600s，而 Agent 每 10～15 秒上报一次——
// 一个桶里一百多个样本只留一个，持续几分钟的 GPU 满载、温度尖峰、功耗墙，落在两个
// 采样点之间就从长窗口曲线上彻底消失。这正是「近期趋势看起来一切平稳、可训练任务
// 确实被降频过」的来源。
//
// 所以 step 足够粗时，把**负载类** GPU 指标单独查成 max_over_time(sel[step])：每个点
// 代表整个桶里的峰值。容量类 / 静态指标（显存总量、功耗上限、时钟上限）峰值与原值
// 相同，没必要；显存空闲量取峰值方向反了（会显得更宽裕），也保持原样。
//
// keep_metric_names 是 VictoriaMetrics 的修饰符（rollup 函数默认去掉 __name__，没有名字
// 就没法拼回样本）。不支持它的后端会报错：此时本次退回裸选择器，并在一段时间内不再
// 尝试，免得每次加载曲线都白跑一个注定失败的查询。

// gpuPeakMinStep 以下裸选择器几乎能落到每个样本上，峰值查询没有意义。
const gpuPeakMinStep int64 = 120

// gpuPeakBackoff 是峰值查询失败后停用它的时长。
const gpuPeakBackoff = 10 * time.Minute

// gpuPeakBackoffUntil 是峰值查询恢复尝试的 Unix 秒（包级变量：不往 Server 上加字段）。
var gpuPeakBackoffUntil atomic.Int64

// gpuPeakMetrics 是取桶内峰值的 GPU 指标：利用率、温度、显存占用、功耗、风扇、
// 节流占比、ECC 错误、进程数——都是「最坏时刻」比「某一刻」更有意义的量。
var gpuPeakMetrics = map[string]bool{
	"aiops_gpu_util_percent":           true,
	"aiops_gpu_util_max_percent":       true,
	"aiops_gpu_temp_c":                 true,
	"aiops_gpu_mem_percent":            true,
	"aiops_gpu_mem_used_bytes":         true,
	"aiops_gpu_mem_util_percent":       true,
	"aiops_gpu_power_watts":            true,
	"aiops_gpu_fan_percent":            true,
	"aiops_gpu_throttle_thermal_ratio": true,
	"aiops_gpu_throttle_power_ratio":   true,
	"aiops_gpu_throttle_hw_ratio":      true,
	"aiops_gpu_ecc_uncorrected":        true,
	"aiops_gpu_proc_count":             true,
}

// splitGPUPeakNames 把要查的指标名分成「取峰值」与「照常取样」两组。
// names 为空表示主机曲线的全量白名单。
func splitGPUPeakNames(names []string) (peak, rest []string) {
	if len(names) == 0 {
		names = hostHistoryMetricNames
	}
	for _, n := range names {
		if gpuPeakMetrics[n] {
			peak = append(peak, n)
		} else {
			rest = append(rest, n)
		}
	}
	return peak, rest
}

// hostHistoryPeakExprNames 是 hostHistoryRangeExprNames 的桶内峰值版本。
func hostHistoryPeakExprNames(hostID string, names []string, step int64) string {
	return fmt.Sprintf(`max_over_time(%s[%ds]) keep_metric_names`, hostHistoryRangeExprNames(hostID, names), step)
}

// gpuPeakEnabled 报告这一次查询是否该走峰值路径。
func gpuPeakEnabled(step int64, now time.Time) bool {
	return step >= gpuPeakMinStep && now.Unix() >= gpuPeakBackoffUntil.Load()
}

// queryHistorySeries 跑主机曲线的 range 查询：粗粒度 step 下负载类 GPU 指标取桶内峰值，
// 其余指标照常取样；两条查询并发发出，结果按序列合并。
func (v *vmWriter) queryHistorySeries(hostID string, from, to, step int64, names []string) ([]promMatrix, bool) {
	peak, rest := splitGPUPeakNames(names)
	if len(peak) == 0 || !gpuPeakEnabled(step, time.Now()) {
		return v.vmQueryRangeSeries(hostHistoryRangeExprNames(hostID, names), from, to, step)
	}
	var (
		wg               sync.WaitGroup
		restSer, peakSer []promMatrix
		restOK, peakOK   bool
	)
	if len(rest) > 0 { // 空名单会被 hostHistoryNameREOf 展开成全量白名单，必须跳过
		wg.Add(1)
		go func() {
			defer wg.Done()
			restSer, restOK = v.vmQueryRangeSeries(hostHistoryRangeExprNames(hostID, rest), from, to, step)
		}()
	}
	peakSer, peakOK = v.vmQueryRangeSeries(hostHistoryPeakExprNames(hostID, peak, step), from, to, step)
	wg.Wait()
	// 后端忽略了 keep_metric_names（序列没有 __name__）时结果拼不回样本，与报错同样处理。
	if peakOK && !allSeriesNamed(peakSer) {
		peakOK = false
	}
	if !peakOK {
		gpuPeakBackoffUntil.Store(time.Now().Add(gpuPeakBackoff).Unix())
		peakSer, peakOK = v.vmQueryRangeSeries(hostHistoryRangeExprNames(hostID, peak), from, to, step)
	}
	// 其余指标那条查询失败时整体按失败处理（与单条查询时一致）：只剩 GPU 的结果
	// 会被当成完整窗口缓存起来，CPU/内存等曲线在整个 TTL 内都是空的。
	if (len(rest) > 0 && !restOK) || (len(rest) == 0 && !peakOK) {
		return nil, false
	}
	out := make([]promMatrix, 0, len(restSer)+len(peakSer))
	out = append(out, restSer...)
	return append(out, peakSer...), true
}

func allSeriesNamed(series []promMatrix) bool {
	for _, s := range series {
		if strings.TrimSpace(s.Labels["__name__"]) == "" {
			return false
		}
	}
	return true
}
