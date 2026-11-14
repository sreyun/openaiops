package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func resetWeatherState(t *testing.T) {
	t.Helper()
	weatherMu.Lock()
	savedCache, savedUse, savedUp := weatherCache, weatherOverrideUse, weatherUpstream
	weatherCache, weatherOverrideUse = map[string]weatherCacheEntry{}, map[string]weatherOverrideBucket{}
	weatherMu.Unlock()
	t.Cleanup(func() {
		weatherMu.Lock()
		weatherCache, weatherOverrideUse, weatherUpstream = savedCache, savedUse, savedUp
		weatherMu.Unlock()
	})
}

// r1-13: the cache is bounded and evicts expired, then oldest entries.
func TestWeatherCacheIsBounded(t *testing.T) {
	resetWeatherState(t)
	weatherMu.Lock()
	defer weatherMu.Unlock()
	base := time.Now().Add(-time.Minute)
	for i := 0; i < weatherCacheMax+50; i++ {
		weatherCachePut(fmt.Sprintf("ip-%d", i), weatherCacheEntry{at: base.Add(time.Duration(i) * time.Millisecond), ttl: weatherCacheTTL})
	}
	if n := len(weatherCache); n > weatherCacheMax {
		t.Fatalf("cache grew to %d entries (cap %d)", n, weatherCacheMax)
	}
	if _, ok := weatherCache["ip-0"]; ok {
		t.Fatal("oldest entry should have been evicted")
	}
	if _, ok := weatherCache[fmt.Sprintf("ip-%d", weatherCacheMax+49)]; !ok {
		t.Fatal("newest entry must be kept")
	}
	// Expired entries are dropped on read.
	weatherCache["old"] = weatherCacheEntry{at: time.Now().Add(-time.Hour), ttl: weatherCacheTTL}
	if _, ok := weatherCacheGet("old", time.Now()); ok {
		t.Fatal("expired entry served from cache")
	}
}

// r1-13: ?ip= must be a public IP, failed lookups are cached briefly, and
// override-driven upstream calls are rate limited per user.
func TestWeatherOverrideValidationNegativeCacheAndQuota(t *testing.T) {
	resetWeatherState(t)
	var hits int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Query().Get("ip") == "203.0.113.9" {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"showapi_res_code":0,"showapi_res_body":{"cityInfo":{"c2":"hangzhou"},"now":{"temperature":"21","weather_code":"00"}}}`)
	}))
	t.Cleanup(up.Close)
	weatherMu.Lock()
	weatherUpstream = up.URL
	weatherMu.Unlock()
	t.Setenv("AIOPS_WEATHER_APPCODE", "test-code")

	srv, tok := newScopedAITestServer(t)
	get := func(ip string) weatherResult {
		req := withScopedSession(httptest.NewRequest(http.MethodGet, "/api/v1/weather?ip="+ip, nil), tok)
		rr := httptest.NewRecorder()
		srv.handleWeather(rr, req)
		var res weatherResult
		_ = json.Unmarshal(rr.Body.Bytes(), &res)
		return res
	}

	for _, bad := range []string{"10.0.0.1", "127.0.0.1", "not-an-ip", "1.2.3.4%26x%3Dy"} {
		if res := get(bad); res.OK || !strings.Contains(res.Reason, "invalid ip") {
			t.Errorf("override %q must be rejected, got %+v", bad, res)
		}
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("rejected overrides reached the upstream %d times", hits)
	}

	if res := get("198.51.100.7"); !res.OK || res.TempC != 21 {
		t.Fatalf("valid override failed: %+v", res)
	}
	// Failed lookup: cached, so a refresh does not hit upstream again.
	get("203.0.113.9")
	get("203.0.113.9")
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Fatalf("upstream hits = %d, want 2 (negative result must be cached)", n)
	}

	// Per-user quota on override lookups that miss the cache.
	for i := 0; i < weatherOverrideMax+5; i++ {
		get(fmt.Sprintf("198.18.%d.%d", i/250, i%250+1))
	}
	if n := atomic.LoadInt32(&hits); n > int32(weatherOverrideMax) {
		t.Fatalf("override lookups not rate limited: %d upstream hits (budget %d)", n, weatherOverrideMax)
	}
}
