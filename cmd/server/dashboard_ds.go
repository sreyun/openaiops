package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ============================================================================
// 仪表盘数据源分发：面板/变量查询按数据源路由到「内置 VictoriaMetrics」或用户配置的
// 外部 Prometheus / Loki。Prometheus 与 VM 同为 Prometheus HTTP API，复用同一套解析。
// ============================================================================

// ---- Prometheus API 响应解析（VM 与外部 Prometheus 通用）----

func parsePromMatrixBody(body []byte) ([]promMatrix, bool) {
	var out struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &out) != nil || out.Status != "success" {
		return nil, false
	}
	series := make([]promMatrix, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		pts := make([][2]float64, 0, len(r.Values))
		for _, pair := range r.Values {
			if len(pair) < 2 {
				continue
			}
			// 必须走 promTsSeconds：直接 .(float64) 断言在时间戳被编码成字符串/
			// json.Number 时会静默得到 0，整条曲线塌到 1970。内置 VM 路径
			// （vmQueryRangeSeries）早就修过这个坑，外部 Prometheus/VM 数据源这条
			// 解析路径却一直漏着——同一个仪表盘换个数据源就画出乱码般的曲线。
			tsSec, ok := promTsSeconds(pair[0])
			if !ok {
				continue
			}
			sv, _ := pair[1].(string)
			f, ok := parsePromSampleValue(sv)
			if !ok {
				continue // 跳过无法解析与 NaN/±Inf 样本
			}
			pts = append(pts, [2]float64{float64(tsSec), f})
		}
		series = append(series, promMatrix{Labels: r.Metric, Points: pts})
	}
	return series, true
}

func parsePromVectorBody(body []byte) ([]promSeries, bool) {
	var out struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &out) != nil || out.Status != "success" {
		return nil, false
	}
	series := make([]promSeries, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		if len(r.Value) < 2 {
			continue
		}
		s, _ := r.Value[1].(string)
		f, ok := parsePromSampleValue(s)
		if !ok {
			continue
		}
		series = append(series, promSeries{Labels: r.Metric, Value: f})
	}
	return series, true
}

// parsePromSampleValue 解析 Prometheus 样本值字符串，NaN / ±Inf 视为无效。
//
// strconv.ParseFloat 能正常解析 "NaN"、"+Inf"、"-Inf"（零分母的比值、空桶上的
// histogram_quantile 都会产出），原来「err != nil 就跳过」的写法根本挡不住它们。
// 这些值一旦进入响应，json.Encoder 在 200 头已发出之后返回 UnsupportedValueError，
// 客户端收到空正文、整块面板（含其余正常序列）全部报错。
func parsePromSampleValue(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// finitePromSeries 去掉即时向量中的 NaN/±Inf（内置 VM 路径的 vmQueryVectorAt 也服务于告警规则，
// 告警语义下 NaN 序列依然算「命中」，所以只在看板分发层过滤，不改底层解析）。
func finitePromSeries(in []promSeries) []promSeries {
	out := in[:0:0]
	for _, se := range in {
		if math.IsNaN(se.Value) || math.IsInf(se.Value, 0) {
			continue
		}
		out = append(out, se)
	}
	return out
}

func parsePromLabelsBody(body []byte) ([]string, bool) {
	var out struct {
		Status string   `json:"status"`
		Data   []string `json:"data"`
	}
	if json.Unmarshal(body, &out) != nil || out.Status != "success" {
		return nil, false
	}
	sort.Strings(out.Data)
	return out.Data, true
}

// ---- 外部 Prometheus 数据源查询（走 dataSourceGet，Basic Auth，不走 SSRF，与监控路径一致）----

func dsPromRange(ds DataSource, promql string, start, end, step int64) ([]promMatrix, bool) {
	if step < 1 {
		step = 60
	}
	q := url.Values{"query": {promql}, "start": {strconv.FormatInt(start, 10)}, "end": {strconv.FormatInt(end, 10)}, "step": {strconv.FormatInt(step, 10)}}
	body, code, err := dataSourceGet(ds, "/api/v1/query_range", q)
	if err != nil || code != 200 {
		return nil, false
	}
	return parsePromMatrixBody(body)
}

// dsPromInstantAt evaluates at unix time `at` (0 = now). See vmQueryVectorAt.
func dsPromInstantAt(ds DataSource, promql string, at int64) ([]promSeries, bool) {
	q := url.Values{"query": {promql}}
	if at > 0 {
		q.Set("time", strconv.FormatInt(at, 10))
	}
	body, code, err := dataSourceGet(ds, "/api/v1/query", q)
	if err != nil || code != 200 {
		return nil, false
	}
	return parsePromVectorBody(body)
}

func dsPromLabelValues(ds DataSource, label, match string) ([]string, bool) {
	if label == "" {
		return nil, false
	}
	q := url.Values{}
	if match != "" {
		q.Set("match[]", match)
	}
	body, code, err := dataSourceGet(ds, "/api/v1/label/"+url.PathEscape(label)+"/values", q)
	if err != nil || code != 200 {
		return nil, false
	}
	return parsePromLabelsBody(body)
}

// dashLogLine 是日志面板的一行（Loki）。
type dashLogLine struct {
	TsMs   int64             `json:"ts_ms"`
	Line   string            `json:"line"`
	Labels map[string]string `json:"labels,omitempty"`
}

// dsLokiRange 对 Loki 执行 LogQL 区间查询，返回最近若干行（新→旧）。
func dsLokiRange(ds DataSource, logql string, startNs, endNs int64, limit int) ([]dashLogLine, bool) {
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	q := url.Values{"query": {logql}, "limit": {strconv.Itoa(limit)}, "start": {strconv.FormatInt(startNs, 10)}, "end": {strconv.FormatInt(endNs, 10)}, "direction": {"backward"}}
	body, code, err := dataSourceGet(ds, "/loki/api/v1/query_range", q)
	if err != nil || code != 200 {
		return nil, false
	}
	var r struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Stream map[string]string `json:"stream"`
				Values [][]string        `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &r) != nil || r.Status != "success" {
		return nil, false
	}
	var lines []dashLogLine
	for _, res := range r.Data.Result {
		for _, v := range res.Values {
			if len(v) != 2 {
				continue
			}
			ns, _ := strconv.ParseInt(v[0], 10, 64)
			lines = append(lines, dashLogLine{TsMs: ns / 1e6, Line: v[1], Labels: res.Stream})
		}
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].TsMs > lines[j].TsMs })
	if len(lines) > limit {
		lines = lines[:limit]
	}
	return lines, true
}

// ---- 数据源分发（Server 方法：按 dsID 路由 VM / 外部 Prometheus）----

// lookupPromDS 返回可用于指标查询的数据源；dsID 为空/"vm"(内置) 或非 prometheus/vm、未启用时 ok=false（回退内置 VM）。
// 外部 VictoriaMetrics 与 Prometheus 同为 Prometheus HTTP API，故 type=vm 与 type=prometheus 同路走。
func (s *Server) lookupPromDS(dsID string) (DataSource, bool) {
	if dsID == "" || dsID == "vm" {
		return DataSource{}, false // 内置 VM
	}
	ds, exists := s.cfg.GetDataSource(dsID)
	if !exists || (ds.Type != "prometheus" && ds.Type != "vm") || !ds.Enabled {
		return DataSource{}, false
	}
	return ds, true
}

// dashBackendReady 报告某数据源当前是否可查（VM 已启用 / 外部 DS 存在且启用）。
func (s *Server) dashBackendReady(dsID string) bool {
	if ds, ok := s.lookupPromDS(dsID); ok {
		return ds.URL != ""
	}
	// 未命中外部 prometheus：若 dsID 指向一个存在但非法的源，仍回退 VM
	return s.vm != nil && s.vm.enabled()
}

// dashDSType 把面板数据源引用（id / 名称）解析为小写类型；返回 "" 表示查询时会落到内置
// VictoriaMetrics（空、"vm"、或解析不到的引用——dashBackendReady 对后者同样回退 VM）。
func (s *Server) dashDSType(ref string) string {
	ref = strings.TrimSpace(ref)
	if s == nil || s.cfg == nil || ref == "" || strings.EqualFold(ref, "vm") {
		return ""
	}
	if ds, ok := s.cfg.ResolveDataSource(ref); ok {
		return strings.ToLower(strings.TrimSpace(ds.Type))
	}
	return ""
}

// dashQueryScope 是一次看板查询的主机范围约束。
//
// 按主机组 / 标签 / 主机 ID 受限的账号，在 GET /hosts/{id}/metrics 上会被 requireHostAccess
// 挡住；但看板的 query / query-instant / query-forecast / var-values / digest 直接对内置
// VictoriaMetrics 执行任意 PromQL——`aiops_cpu_percent{host="h2"}` 或
// `label_values(aiops_cpu_percent, instance)` 就能拿到范围外主机的全部指标与主机清单。
// 这里对内置 VM 统一附加 extra_filters[]：只放行授权主机的序列，以及**没有 host 标签**的
// 平台级序列（与无主机事件/告警对受限账号可见的既有规则一致）。外部 Prometheus / Loki
// 无法强制附加过滤，受限账号一律拒绝。
type dashQueryScope struct {
	restricted bool
	filter     string // VictoriaMetrics extra_filters[] 序列选择器
}

// filters 返回需附加到内置 VM 查询上的 extra_filters[]；不受限时为 nil。
func (sc dashQueryScope) filters() []string {
	if !sc.restricted {
		return nil
	}
	return []string{sc.filter}
}

// dashScopeFor 计算当前请求账号的看板查询范围。管理员、未设主机范围的账号不受限；
// 无法识别会话（auth 未初始化的内部调用）时同样不受限，与 filterHostsForUser 一致。
func (s *Server) dashScopeFor(r *http.Request) dashQueryScope {
	if s == nil || s.auth == nil || s.cfg == nil || r == nil {
		return dashQueryScope{}
	}
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return dashQueryScope{}
	}
	return dashQueryScope{restricted: true, filter: dashHostScopeFilter(s.allowedHostIDsFor(u))}
}

// allowedHostIDsFor 枚举账号可访问的主机 ID（当前主机清单中判定通过的 + 显式授权的 ID）。
func (s *Server) allowedHostIDsFor(u AccountConfig) []string {
	can := s.hostAccessFor(u)
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, id := range u.AllowedHostIDs {
		add(id)
	}
	if s.store != nil {
		for _, h := range s.store.ListHosts() {
			if h != nil && can(h.ID) {
				add(h.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// dashHostScopeFilter 构造 {host=~"(?:id1|id2)?"}：VictoriaMetrics/Prometheus 的正则匹配
// 是全锚定的，可空分组让**没有 host 标签**的平台级序列同样通过；空授权列表即只剩平台级序列。
func dashHostScopeFilter(ids []string) string {
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		quoted = append(quoted, regexp.QuoteMeta(id))
	}
	re := "(?:" + strings.Join(quoted, "|") + ")?"
	return "{host=~" + strconv.Quote(re) + "}"
}

// dashScopeDeniesDS 报告受限账号是否不能查询该数据源：外部 Prometheus/VM 上无法强制附加
// 主机过滤，只能拒绝；内置 VM 走 extra_filters。
func (s *Server) dashScopeDeniesDS(sc dashQueryScope, dsID string) bool {
	if !sc.restricted {
		return false
	}
	_, external := s.lookupPromDS(dsID)
	return external
}

// dashRangeSeries / dashVectorAt / dashLabelValues 的 extraFilters 只作用于内置 VM；
// 带过滤调用却命中外部数据源时失败关闭（返回 ok=false），绝不在无过滤的情况下放行。

func (s *Server) dashRangeSeries(dsID, promql string, from, to, step int64, extraFilters ...string) ([]promMatrix, bool) {
	if ds, ok := s.lookupPromDS(dsID); ok {
		if len(extraFilters) > 0 {
			return nil, false
		}
		return dsPromRange(ds, promql, from, to, step)
	}
	if s.vm == nil || !s.vm.enabled() {
		return nil, false
	}
	return s.vm.vmQueryRangeSeries(promql, from, to, step, extraFilters...)
}

// dashVectorAt runs an instant query evaluated at unix time `at` (0 = now).
func (s *Server) dashVectorAt(dsID, promql string, at int64, extraFilters ...string) ([]promSeries, bool) {
	if ds, ok := s.lookupPromDS(dsID); ok {
		if len(extraFilters) > 0 {
			return nil, false
		}
		return dsPromInstantAt(ds, promql, at)
	}
	if s.vm == nil || !s.vm.enabled() {
		return nil, false
	}
	vec, ok := s.vm.vmQueryVectorAt(promql, at, extraFilters...)
	if !ok {
		return nil, false
	}
	return finitePromSeries(vec), true
}

func (s *Server) dashLabelValues(dsID, label, match string, extraFilters ...string) ([]string, bool) {
	if ds, ok := s.lookupPromDS(dsID); ok {
		if len(extraFilters) > 0 {
			return nil, false
		}
		return dsPromLabelValues(ds, label, match)
	}
	if s.vm == nil || !s.vm.enabled() {
		return nil, false
	}
	return s.vm.vmLabelValues(label, match, extraFilters...)
}
