package main

import (
	"net/http"
	"testing"
)

// r1-8: the weekly online eval is labelled with cheap_model, so it must actually
// call cheap_model. It used to call the primary model and record cheap_model as
// the evaluated model.
func TestWeeklyEvalCallsTheModelItReports(t *testing.T) {
	ep, stub := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		writeStubJSON(w, "根因：磁盘写满。处置：清理日志。", 100, 10)
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "primary-expensive", CheapModel: "cheap-eval", APIKey: "k"})

	sum, err := srv.runWeeklyEval()
	if err != nil {
		t.Fatalf("runWeeklyEval: %v", err)
	}
	if sum.Model != "cheap-eval" {
		t.Fatalf("summary model = %q, want cheap-eval", sum.Model)
	}
	if stub.count() == 0 {
		t.Fatal("eval made no provider calls")
	}
	for i := 0; i < stub.count(); i++ {
		if got := stub.req(i)["model"]; got != sum.Model {
			t.Fatalf("request %d used model %v, summary claims %q", i, got, sum.Model)
		}
	}

	// Without a cheap model the primary is both used and reported.
	if got := weeklyEvalConfig(AIConfig{Model: "p"}).Model; got != "p" {
		t.Fatalf("weeklyEvalConfig without cheap model = %q", got)
	}
}
