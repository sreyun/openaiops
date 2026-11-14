package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVMForGPUPeak serves query_range: raw selectors get one CPU + one GPU point,
// max_over_time queries get the bucket peak (or an error when rejectPeak is set).
func fakeVMForGPUPeak(t *testing.T, rejectPeak bool, ts int64) (*vmWriter, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/query_range") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query().Get("query")
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		peak := strings.HasPrefix(q, "max_over_time(")
		if peak && rejectPeak {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"status":"error","error":"unknown modifier keep_metric_names"}`))
			return
		}
		var result []map[string]any
		gpu := map[string]string{"__name__": "aiops_gpu_util_percent", "host": "h-1", "gpu": "A100", "gpu_index": "0"}
		if peak {
			result = append(result, map[string]any{"metric": gpu, "values": [][]any{{float64(ts), "97"}}})
		} else {
			if strings.Contains(q, "aiops_cpu_percent") {
				result = append(result, map[string]any{
					"metric": map[string]string{"__name__": "aiops_cpu_percent", "host": "h-1"},
					"values": [][]any{{float64(ts), "12"}},
				})
			}
			if strings.Contains(q, "aiops_gpu_util_percent") {
				result = append(result, map[string]any{"metric": gpu, "values": [][]any{{float64(ts), "8"}}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(vm.Close)
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.mu.Lock()
	cfg.cfg.VM = VMConfig{Enabled: true, URL: vm.URL}
	cfg.mu.Unlock()
	return newVMWriter(cfg), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), queries...)
	}
}

func resetGPUPeakBackoff(t *testing.T) {
	t.Helper()
	gpuPeakBackoffUntil.Store(0)
	t.Cleanup(func() { gpuPeakBackoffUntil.Store(0) })
}

func gpuUtilAt(t *testing.T, w *vmWriter, from, to, step int64) (float64, float64) {
	t.Helper()
	out, ok := w.queryHistoryRangeNames("h-1", from, to, step, []string{"aiops_cpu_percent", "aiops_gpu_util_percent"})
	if !ok || len(out) == 0 {
		t.Fatal("history query returned nothing")
	}
	last := out[len(out)-1]
	if len(last.GPUs) == 0 {
		t.Fatalf("GPU series lost in the join: %+v", last)
	}
	return last.CPUPercent, last.GPUs[0].UtilPercent
}

// A 7-day window steps every ~21 minutes: the GPU load must be the bucket peak,
// not whichever sample happened to sit on the step boundary.
func TestHostHistoryLongWindowKeepsGPUPeaks(t *testing.T) {
	resetGPUPeakBackoff(t)
	to := time.Now().Unix()
	from := to - 7*24*3600
	step := adaptiveHistoryStep(from, to)
	if step < gpuPeakMinStep {
		t.Fatalf("7d step %d unexpectedly below the peak threshold", step)
	}
	w, queries := fakeVMForGPUPeak(t, false, to-step)
	cpu, util := gpuUtilAt(t, w, from, to, step)
	if util != 97 {
		t.Fatalf("GPU util = %v, want the bucket peak 97 (raw sample was 8)", util)
	}
	if cpu != 12 {
		t.Fatalf("CPU must still come from the raw query, got %v", cpu)
	}
	var peakQ, rawQ string
	for _, q := range queries() {
		if strings.HasPrefix(q, "max_over_time(") {
			peakQ = q
		} else {
			rawQ = q
		}
	}
	if !strings.Contains(peakQ, "keep_metric_names") || !strings.Contains(peakQ, "aiops_gpu_util_percent") ||
		!strings.Contains(peakQ, "["+itoa64(step)+"s]") {
		t.Fatalf("peak query malformed: %q", peakQ)
	}
	if strings.Contains(rawQ, "aiops_gpu_util_percent") {
		t.Fatalf("GPU load must not also be fetched raw (double series): %q", rawQ)
	}
}

// Short windows keep the single raw query: the step already lands on nearly
// every sample, so a second query would only cost latency.
func TestHostHistoryShortWindowSingleQuery(t *testing.T) {
	resetGPUPeakBackoff(t)
	to := time.Now().Unix()
	from := to - 3600
	step := adaptiveHistoryStep(from, to)
	w, queries := fakeVMForGPUPeak(t, false, to-step)
	if _, util := gpuUtilAt(t, w, from, to, step); util != 8 {
		t.Fatalf("1h window must use the raw sample, got %v", util)
	}
	if qs := queries(); len(qs) != 1 || strings.HasPrefix(qs[0], "max_over_time(") {
		t.Fatalf("want exactly one raw query, got %q", qs)
	}
}

// A backend without keep_metric_names must not lose the GPU curve: fall back to
// the raw selector this time and stop trying for a while.
func TestHostHistoryGPUPeakFallsBackWhenUnsupported(t *testing.T) {
	resetGPUPeakBackoff(t)
	to := time.Now().Unix()
	from := to - 7*24*3600
	step := adaptiveHistoryStep(from, to)
	w, queries := fakeVMForGPUPeak(t, true, to-step)
	cpu, util := gpuUtilAt(t, w, from, to, step)
	if util != 8 || cpu != 12 {
		t.Fatalf("fallback lost data: cpu=%v util=%v", cpu, util)
	}
	if gpuPeakBackoffUntil.Load() <= time.Now().Unix() {
		t.Fatal("a rejected peak query must back off")
	}
	n := len(queries())
	gpuUtilAt(t, w, from, to, step)
	for _, q := range queries()[n:] {
		if strings.HasPrefix(q, "max_over_time(") {
			t.Fatalf("peak query retried during backoff: %q", q)
		}
	}
}

func TestSplitGPUPeakNamesKeepsCapacityRaw(t *testing.T) {
	peak, rest := splitGPUPeakNames(nil)
	inPeak := map[string]bool{}
	for _, n := range peak {
		inPeak[n] = true
	}
	for _, n := range []string{"aiops_gpu_util_percent", "aiops_gpu_temp_c", "aiops_gpu_power_watts"} {
		if !inPeak[n] {
			t.Fatalf("%s should be peak-sampled", n)
		}
	}
	for _, n := range []string{"aiops_gpu_mem_free_bytes", "aiops_gpu_mem_total_bytes", "aiops_gpu_power_limit_watts", "aiops_gpus_count", "aiops_cpu_percent"} {
		if inPeak[n] {
			t.Fatalf("%s must stay raw", n)
		}
	}
	if len(peak)+len(rest) != len(hostHistoryMetricNames) {
		t.Fatalf("split lost names: %d+%d != %d", len(peak), len(rest), len(hostHistoryMetricNames))
	}
	// Every peak metric must be a real GPU history series (catches renames).
	known := map[string]bool{}
	for _, n := range gpuHistoryMetricNames() {
		known[n] = true
	}
	for n := range gpuPeakMetrics {
		if !known[n] {
			t.Fatalf("gpuPeakMetrics names unknown series %q", n)
		}
	}
}
