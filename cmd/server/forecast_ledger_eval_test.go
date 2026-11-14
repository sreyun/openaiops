package main

import (
	"testing"
	"time"
)

// r1-6: evaluation runs unlocked (one range query per due ledger) and used to
// write its pre-evaluation snapshot back, dropping every forecast recorded in the
// meantime. Ledgers appended during evaluation must survive, and evaluated ones
// must be marked on the live slice.
func TestEvaluateForecastLedgersKeepsConcurrentAppends(t *testing.T) {
	fcLearn.mu.Lock()
	savedLedgers, savedCalibs, savedPath := fcLearn.Ledgers, fcLearn.Calibs, fcLearn.path
	fcLearn.Ledgers, fcLearn.Calibs, fcLearn.path = nil, map[string]*forecastCalibration{}, ""
	fcLearn.mu.Unlock()
	t.Cleanup(func() {
		fcLearn.mu.Lock()
		fcLearn.Ledgers, fcLearn.Calibs, fcLearn.path = savedLedgers, savedCalibs, savedPath
		fcLearn.mu.Unlock()
	})

	srv, _ := newTestServer(t)
	now := time.Now().Unix()
	band := []forecastPoint{{TS: float64(now - 3000), Value: 10}, {TS: float64(now - 2000), Value: 11}}
	// Due: predicted an hour ago with a 30-minute horizon.
	srv.noteForecastLedger("key-due", "damped-holt", "up", band, now-3600, 1800, 60, 10)
	// Never evaluable and long past its horizon: settled without a result.
	srv.noteForecastLedger("key-stale", "flat", "up", band, now-3*24*3600, 1800, 60, 10)

	calls := 0
	srv.evaluateForecastLedgersWith(func(L *forecastLedger) (forecastEvalResult, bool) {
		calls++
		// A new forecast arrives while the cycle is still evaluating.
		srv.noteForecastLedger("key-new", "damped-holt", "up", band, now, 1800, 60, 10)
		if L.Key == "key-stale" {
			return forecastEvalResult{}, false
		}
		return forecastEvalResult{key: L.Key, method: L.Method, mape: 5, scale: 1, n: 2, predMid: 10, actMid: 10}, true
	})
	if calls != 2 {
		t.Fatalf("evaluator calls = %d, want 2", calls)
	}

	fcLearn.mu.Lock()
	defer fcLearn.mu.Unlock()
	state := map[string]bool{}
	newCount := 0
	for _, L := range fcLearn.Ledgers {
		if L.Key == "key-new" {
			newCount++
			if L.Evaluated {
				t.Error("ledger recorded during evaluation must not be marked evaluated")
			}
			continue
		}
		state[L.Key] = L.Evaluated
	}
	if newCount == 0 {
		t.Fatal("forecasts recorded during evaluation were dropped")
	}
	if !state["key-due"] || !state["key-stale"] {
		t.Fatalf("evaluated / stale ledgers not settled on the live slice: %v", state)
	}
	if c := fcLearn.Calibs["key-due"]; c == nil || c.EvalCount != 1 {
		t.Fatalf("calibration not updated: %+v", c)
	}
}
