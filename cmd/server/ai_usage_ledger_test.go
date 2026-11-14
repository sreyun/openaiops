package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// stubAIProvider is a local OpenAI-compatible endpoint whose behaviour is chosen
// per request; it records every decoded request body.
type stubAIProvider struct {
	mu   sync.Mutex
	reqs []map[string]any
}

func (p *stubAIProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reqs)
}

func (p *stubAIProvider) req(i int) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i < 0 || i >= len(p.reqs) {
		return nil
	}
	return p.reqs[i]
}

func newStubAIProvider(t *testing.T, handle func(w http.ResponseWriter, body map[string]any, n int)) (*httptest.Server, *stubAIProvider) {
	t.Helper()
	p := &stubAIProvider{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		p.reqs = append(p.reqs, body)
		n := len(p.reqs)
		p.mu.Unlock()
		handle(w, body, n)
	}))
	t.Cleanup(srv.Close)
	return srv, p
}

// writeStubStream answers a streaming request with content deltas followed by
// optional usage frames (each frame is a cumulative total, as gateways send them).
func writeStubStream(w http.ResponseWriter, chunks []string, usages ...[2]int) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, c := range chunks {
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", jsonQuote(c))
	}
	for _, u := range usages {
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", u[0], u[1])
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func writeStubJSON(w http.ResponseWriter, content string, prompt, completion int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`,
		jsonQuote(content), prompt, completion)
}

func findAIStat(t *testing.T, s *Server, task string) aiCallStat {
	t.Helper()
	for _, st := range s.aiStats.snapshot()["recent"].([]aiCallStat) {
		if st.Task == task {
			return st
		}
	}
	t.Fatalf("no AI call booked for task %q", task)
	return aiCallStat{}
}

func newAIStubServer(t *testing.T, cfg AIConfig) *Server {
	t.Helper()
	srv, _ := newTestServer(t)
	if err := srv.cfg.SetAIConfig(cfg); err != nil {
		t.Fatalf("SetAIConfig: %v", err)
	}
	return srv
}

// r1-2: provider usage must reach the ledger. Each provider call used to open and
// delete its own usage slot, so recordAICallActor never saw the usage and every
// call was booked as "estimated" from the reply length only.
func TestStreamedAssistBooksExactProviderUsage(t *testing.T) {
	ep, stub := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		// Two cumulative usage frames: the newest one wins within a request.
		writeStubStream(w, []string{"hello ", "world"}, [2]int{5, 1}, [2]int{1200, 34})
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m-primary", APIKey: "k"})

	rec := httptest.NewRecorder()
	reply := srv.streamOrchestratedAssist(context.Background(), rec, srv.cfg.AIConfig(), "generic", "hi", "", nil, "alice", "", false)
	if reply != "hello world" {
		t.Fatalf("reply = %q", reply)
	}
	st := findAIStat(t, srv, "generic")
	if st.UsageSource != "exact" || st.PromptTokens != 1200 || st.CompletionTokens != 34 {
		t.Fatalf("usage not booked exactly: %+v", st)
	}
	// Streams only carry usage when asked for it.
	so, _ := stub.req(0)["stream_options"].(map[string]any)
	if so == nil || so["include_usage"] != true {
		t.Fatalf("stream request did not ask for usage: %v", stub.req(0))
	}
}

// Usage of several provider requests under one ledger slot accumulates
// (fallback, thinking retry, MoA, agent-loop turns).
func TestUsageSlotAccumulatesAcrossProviderCalls(t *testing.T) {
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		writeStubJSON(w, "ok", 10*n, n)
	})
	cfg := AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m", APIKey: "k"}
	ctx, slot := withAIUsageSlot(context.Background())
	defer endAIUsageSlot(slot)
	msgs := []map[string]string{{"role": "user", "content": "x"}}
	for i := 0; i < 2; i++ {
		if _, _, err := aiChatVOpts(ctx, cfg, msgs, nil, nil, aiCallOpts{}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	p, c, ok := takeCapturedAIUsageCtx(ctx)
	if !ok || p != 30 || c != 3 {
		t.Fatalf("accumulated usage = %d/%d ok=%v, want 30/3", p, c, ok)
	}
	// A provider call outside any ledger slot books nothing anywhere.
	if _, _, err := aiChatVOpts(context.Background(), cfg, msgs, nil, nil, aiCallOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := takeCapturedAIUsageCtx(context.Background()); ok {
		t.Fatal("slot-less call must not leak usage into a global")
	}
}

// A gateway that rejects stream_options is retried once without it.
func TestStreamRetriesWithoutStreamOptionsOnRejection(t *testing.T) {
	ep, stub := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		if _, has := body["stream_options"]; has {
			http.Error(w, `{"error":{"message":"Unrecognized request argument supplied: stream_options"}}`, http.StatusBadRequest)
			return
		}
		writeStubStream(w, []string{"fine"})
	})
	cfg := AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m", APIKey: "k"}
	rec := httptest.NewRecorder()
	reply, err := streamChat(context.Background(), rec, cfg, []map[string]string{{"role": "user", "content": "x"}}, nil)
	if err != nil || reply != "fine" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	if stub.count() != 2 {
		t.Fatalf("want 2 requests (with, then without stream_options), got %d", stub.count())
	}
	if strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("no error frame expected: %s", rec.Body.String())
	}
}

// r1-3: a primary failure must fall back silently; the client sees no error
// frame and the call is booked under the fallback model as a success.
func TestStreamFallbackDoesNotLeakPrimaryErrorFrame(t *testing.T) {
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		if body["model"] == "m-primary" {
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
			return
		}
		writeStubStream(w, []string{"fallback answer"}, [2]int{77, 7})
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m-primary", FallbackModels: "m-fb", APIKey: "k"})

	rec := httptest.NewRecorder()
	reply := srv.streamOrchestratedAssist(context.Background(), rec, srv.cfg.AIConfig(), "generic", "hi", "", nil, "alice", "", false)
	body := rec.Body.String()
	if reply != "fallback answer" {
		t.Fatalf("reply = %q body=%s", reply, body)
	}
	if strings.Contains(body, `data: {"error"`) {
		t.Fatalf("primary failure leaked an error frame before the fallback answer:\n%s", body)
	}
	if !strings.Contains(body, `"fallback_model":"m-fb"`) {
		t.Fatalf("fallback meta frame missing:\n%s", body)
	}
	st := findAIStat(t, srv, "generic")
	if !st.OK || st.Model != "m-fb" || st.UsageSource != "exact" || st.PromptTokens != 77 {
		t.Fatalf("fallback call booked wrongly: %+v", st)
	}
}

// When everything fails the client gets exactly ONE error frame and the call is
// booked as failed (it used to be booked ok=true with an empty error).
func TestStreamTotalFailureWritesOneErrorFrameAndBooksFailure(t *testing.T) {
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		http.Error(w, "down", http.StatusBadGateway)
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m-primary", FallbackModels: "m-fb1,m-fb2", APIKey: "k"})

	rec := httptest.NewRecorder()
	srv.streamOrchestratedAssist(context.Background(), rec, srv.cfg.AIConfig(), "generic", "hi", "", nil, "alice", "", false)
	if n := strings.Count(rec.Body.String(), `data: {"error"`); n != 1 {
		t.Fatalf("want exactly one error frame, got %d:\n%s", n, rec.Body.String())
	}
	st := findAIStat(t, srv, "generic")
	if st.OK || st.Error == "" {
		t.Fatalf("failed call must be booked as failed with its error: %+v", st)
	}
}

// The enable_thinking auto-retry was dead code on the streaming path because the
// provider error never reached the caller.
func TestStreamAssistRetriesWithEnableThinking(t *testing.T) {
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		if body["enable_thinking"] != true {
			http.Error(w, `{"error":{"message":"The value of the enable_thinking parameter is restricted to True."}}`, http.StatusBadRequest)
			return
		}
		writeStubStream(w, []string{"thought through"})
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "qwen3-test", APIKey: "k"})

	rec := httptest.NewRecorder()
	reply := srv.streamOrchestratedAssist(context.Background(), rec, srv.cfg.AIConfig(), "promql", "cpu usage", "", nil, "alice", "", false)
	if reply == "" || !strings.Contains(reply, "thought through") {
		t.Fatalf("thinking retry did not run: reply=%q body=%s", reply, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `data: {"error"`) {
		t.Fatalf("recovered call must not show an error frame:\n%s", rec.Body.String())
	}
}

// r1-10: background calls book into the same ledger (task, actor "system").
func TestBackgroundInspectionIsBooked(t *testing.T) {
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		writeStubJSON(w, "整体健康", 900, 40)
	})
	srv := newAIStubServer(t, AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m", APIKey: "k"})
	srv.bindAICallLedger()
	t.Cleanup(func() { aiCallLedger.Store(nil) })

	rep := srv.ai.RunInspection("manual")
	if rep.Source != "ai" {
		t.Fatalf("inspection did not use AI: %+v", rep)
	}
	st := findAIStat(t, srv, "inspect")
	if st.Actor != aiActorSystem || st.UsageSource != "exact" || st.PromptTokens != 900 || st.CompletionTokens != 40 {
		t.Fatalf("background inspection booked wrongly: %+v", st)
	}
}

// r1-11: cost is priced at the model that served the call.
func TestAICostUsesPerModelPricing(t *testing.T) {
	cfg := AIConfig{
		InputPricePer1M: 10, OutputPricePer1M: 20,
		ModelPricingJSON: `{"cheap-m":{"input_per_1m":1,"output_per_1m":2}}`,
	}
	if got := estimateAICostForModel(cfg, "cheap-m", 1_000_000, 1_000_000, 0); got < 2.99 || got > 3.01 {
		t.Fatalf("cheap model cost = %v, want 3", got)
	}
	if got := estimateAICostForModel(cfg, "other", 1_000_000, 0, 0); got < 9.99 || got > 10.01 {
		t.Fatalf("unpriced model falls back to global price: got %v, want 10", got)
	}

	srv := &Server{aiStats: newAIStatsHub(), cfg: newTestConfigStore(t)}
	if err := srv.cfg.SetAIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, slot := withAIUsageSlot(context.Background())
	defer endAIUsageSlot(slot)
	captureAIUsageCtx(ctx, 1_000_000, 0)
	srv.recordAICallActor(ctx, "chat", "cheap-m", "u", 1, true, "", 0, 0, "x")
	if st := findAIStat(t, srv, "chat"); st.CostEstimate < 0.99 || st.CostEstimate > 1.01 {
		t.Fatalf("ledger cost = %v, want 1 (cheap-m input price)", st.CostEstimate)
	}
}

// r1-11: MaxCostPerQueryCNY is enforced before any provider request.
func TestCostGuardrailBlocksOversizedPrompt(t *testing.T) {
	ep, stub := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		writeStubStream(w, []string{"should not run"})
	})
	srv := newAIStubServer(t, AIConfig{
		Enabled: true, Endpoint: ep.URL, Model: "m", APIKey: "k",
		InputPricePer1M: 1_000_000, MaxCostPerQueryCNY: 0.01,
	})
	rec := httptest.NewRecorder()
	reply := srv.streamOrchestratedAssist(context.Background(), rec, srv.cfg.AIConfig(), "generic", strings.Repeat("x", 2000), "", nil, "alice", "", false)
	if reply != "" || stub.count() != 0 {
		t.Fatalf("guardrail not enforced: reply=%q provider requests=%d", reply, stub.count())
	}
	if !strings.Contains(rec.Body.String(), "max_cost_per_query_cny") {
		t.Fatalf("client should see the guardrail error: %s", rec.Body.String())
	}
	if _, err := srv.runAssistTaskSyncAs(context.Background(), "generic", "alice", strings.Repeat("x", 2000), ""); err == nil || stub.count() != 0 {
		t.Fatalf("sync assist must be refused too: err=%v requests=%d", err, stub.count())
	}
}
