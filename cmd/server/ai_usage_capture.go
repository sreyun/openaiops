package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
)

// AI usage slots bind the token usage a provider reports to the logical AI call
// that books it in the ledger (recordAICallActor), without process-global state
// that concurrent calls could cross-talk through (串号).
//
// There are two levels:
//
//   - withAIUsageSlot is opened by whoever books the ledger row (an HTTP handler,
//     a background job). The SAME ctx must later reach recordAICallActor.
//   - beginAIUsageCall is opened by every provider request (aiChatVOpts and the
//     streaming variants). Inside one request the newest usage frame wins (gateways
//     that stream usage resend the cumulative total on each chunk). When the
//     request ends, its usage is ADDED to the enclosing slot, so fallback models,
//     thinking retries, MoA proposals and agent-loop turns accumulate into the one
//     ledger row that the caller books.
//
// Earlier each provider call opened and deleted its own slot, so the usage was
// gone before the caller could read it: no call was ever booked as "exact" and the
// cost ledger priced replies only, ignoring the (usually much larger) prompt.
type aiUsageSlot struct {
	mu                 sync.Mutex
	prompt, completion int
	set                bool
}

type aiUsageCtxKey struct{}

var (
	aiUsageSeq   uint64
	aiUsageSlots sync.Map // uint64 -> *aiUsageSlot
)

// withAIUsageSlot opens a ledger-level slot. Pair it with endAIUsageSlot.
func withAIUsageSlot(ctx context.Context) (context.Context, uint64) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := atomic.AddUint64(&aiUsageSeq, 1)
	aiUsageSlots.Store(id, &aiUsageSlot{})
	return context.WithValue(ctx, aiUsageCtxKey{}, id), id
}

func endAIUsageSlot(id uint64) {
	aiUsageSlots.Delete(id)
}

// aiUsageSlotOf returns the innermost live slot bound to ctx.
func aiUsageSlotOf(ctx context.Context) *aiUsageSlot {
	if ctx == nil {
		return nil
	}
	id, ok := ctx.Value(aiUsageCtxKey{}).(uint64)
	if !ok {
		return nil
	}
	v, ok := aiUsageSlots.Load(id)
	if !ok {
		return nil
	}
	return v.(*aiUsageSlot)
}

// beginAIUsageCall binds a slot to ONE provider request and returns the function
// that closes it, adding the captured usage to the enclosing slot. Without an
// enclosing slot the usage is dropped: nobody books this call, and guessing an
// owner is exactly the cross-request mix-up these slots exist to prevent.
func beginAIUsageCall(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent := aiUsageSlotOf(ctx)
	callCtx, id := withAIUsageSlot(ctx)
	return callCtx, func() {
		v, ok := aiUsageSlots.LoadAndDelete(id)
		if !ok || parent == nil {
			return
		}
		call := v.(*aiUsageSlot)
		call.mu.Lock()
		p, c, set := call.prompt, call.completion, call.set
		call.mu.Unlock()
		if !set {
			return
		}
		parent.mu.Lock()
		parent.prompt += p
		parent.completion += c
		parent.set = true
		parent.mu.Unlock()
	}
}

// captureAIUsageCtx records the usage reported for the current provider request.
// The newest report wins within one request (see beginAIUsageCall).
func captureAIUsageCtx(ctx context.Context, promptTok, completionTok int) {
	if promptTok <= 0 && completionTok <= 0 {
		return
	}
	slot := aiUsageSlotOf(ctx)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.prompt = promptTok
	slot.completion = completionTok
	slot.set = true
	slot.mu.Unlock()
}

// takeCapturedAIUsageCtx reads and resets the usage accumulated in ctx's slot.
func takeCapturedAIUsageCtx(ctx context.Context) (promptTok, completionTok int, ok bool) {
	slot := aiUsageSlotOf(ctx)
	if slot == nil {
		return 0, 0, false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if !slot.set {
		return 0, 0, false
	}
	promptTok, completionTok = slot.prompt, slot.completion
	slot.set = false
	slot.prompt, slot.completion = 0, 0
	return promptTok, completionTok, true
}

// captureAIUsageFromJSONCtx extracts usage from a chat/completions JSON object
// or SSE data payload and binds it to this call's usage slot.
func captureAIUsageFromJSONCtx(ctx context.Context, raw []byte) {
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return
	}
	p, c := tokenUsage(v)
	captureAIUsageCtx(ctx, p, c)
}

type aiModelAgg struct {
	Count        int     `json:"count"`
	Fail         int     `json:"fail"`
	Tokens       int64   `json:"tokens"`        // 精确 token（provider usage 捕获）
	ApproxTokens int64   `json:"approx_tokens"` // 估算 token（字符粗估）
	Cost         float64 `json:"cost"`
	AvgMs        int64   `json:"avg_ms"`
}

func (p *pgStore) aiCallByModelFromPG(sinceTs int64) map[string]aiModelAgg {
	out := map[string]aiModelAgg{}
	if p == nil || p.db == nil {
		return out
	}
	rows, err := p.db.Query(`
SELECT COALESCE(NULLIF(model,''),'(unknown)'),
       COUNT(*),
       COALESCE(SUM(CASE WHEN NOT ok THEN 1 ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN usage_source='exact' THEN prompt_tokens+completion_tokens ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN usage_source<>'exact' THEN approx_tokens ELSE 0 END),0),
       COALESCE(SUM(cost_estimate),0),
       COALESCE(SUM(latency_ms),0)
FROM ai_call_events_p WHERE ts >= $1
GROUP BY 1 ORDER BY COUNT(*) DESC LIMIT 40`, sinceTs)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var cnt, fl int
		var tokens, approxTokens, latencySum int64
		var costF float64
		if rows.Scan(&model, &cnt, &fl, &tokens, &approxTokens, &costF, &latencySum) != nil {
			continue
		}
		avg := int64(0)
		if cnt > 0 {
			avg = latencySum / int64(cnt)
		}
		out[model] = aiModelAgg{Count: cnt, Fail: fl, Tokens: tokens, ApproxTokens: approxTokens, Cost: costF, AvgMs: avg}
	}
	noteRowsErr("aiCallByModelFromPG", rows)
	return out
}

type aiTaskCostAgg struct {
	Count  int     `json:"count"`
	Fail   int     `json:"fail"`
	Cost   float64 `json:"cost"`
	Tokens int64   `json:"tokens"`
	AvgMs  int64   `json:"avg_ms"`
}

func (p *pgStore) aiCallByTaskCostFromPG(sinceTs int64) map[string]aiTaskCostAgg {
	out := map[string]aiTaskCostAgg{}
	if p == nil || p.db == nil {
		return out
	}
	rows, err := p.db.Query(`
SELECT COALESCE(NULLIF(task,''),'(unknown)'),
       COUNT(*),
       COALESCE(SUM(CASE WHEN NOT ok THEN 1 ELSE 0 END),0),
       COALESCE(SUM(cost_estimate),0),
       COALESCE(SUM(CASE WHEN usage_source='exact' THEN prompt_tokens+completion_tokens ELSE 0 END),0),
       COALESCE(SUM(CASE WHEN usage_source<>'exact' THEN approx_tokens ELSE 0 END),0),
       COALESCE(SUM(latency_ms),0)
FROM ai_call_events_p WHERE ts >= $1
GROUP BY 1 ORDER BY SUM(cost_estimate) DESC NULLS LAST LIMIT 40`, sinceTs)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var task string
		var cnt, fl int
		var costF float64
		var tokens, approxTokens, latSum int64
		if rows.Scan(&task, &cnt, &fl, &costF, &tokens, &approxTokens, &latSum) != nil {
			continue
		}
		avg := int64(0)
		if cnt > 0 {
			avg = latSum / int64(cnt)
		}
		out[task] = aiTaskCostAgg{Count: cnt, Fail: fl, Cost: costF, Tokens: tokens, AvgMs: avg}
	}
	noteRowsErr("aiCallByTaskCostFromPG", rows)
	return out
}

// aiRouteReasonAgg 按模型路由原因（task_models/cheap_model/primary/fallback）聚合调用与成本。
// 这是「智能路由决策可审计」的核心视图：能看出多少调用走了 cheap、多少走了 fallback、
// 各自花了多少钱——验证路由是否如配置所愿工作。
type aiRouteReasonAgg struct {
	Count int     `json:"count"`
	Fail  int     `json:"fail"`
	Cost  float64 `json:"cost"`
	AvgMs int64   `json:"avg_ms"`
}

func (p *pgStore) aiCallByRouteReasonFromPG(sinceTs int64) map[string]aiRouteReasonAgg {
	out := map[string]aiRouteReasonAgg{}
	if p == nil || p.db == nil {
		return out
	}
	rows, err := p.db.Query(`
SELECT COALESCE(NULLIF(route_reason,''),'(none)'),
       COUNT(*),
       COALESCE(SUM(CASE WHEN NOT ok THEN 1 ELSE 0 END),0),
       COALESCE(SUM(cost_estimate),0),
       COALESCE(AVG(latency_ms),0)::bigint
FROM ai_call_events_p WHERE ts >= $1
GROUP BY 1 ORDER BY COUNT(*) DESC`, sinceTs)
	if err != nil {
		slog.Warn("PG 查询 AI 路由原因统计失败", "err", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		var cnt, fl int
		var costF float64
		var avg int64
		if rows.Scan(&r, &cnt, &fl, &costF, &avg) != nil {
			continue
		}
		out[r] = aiRouteReasonAgg{Count: cnt, Fail: fl, Cost: costF, AvgMs: avg}
	}
	noteRowsErr("aiCallByRouteReasonFromPG", rows)
	return out
}
