package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// handleAICopilotContext aggregates on-call / incident / skill hints for the
// On-call Copilot workspace (Wave 3 minimal surface).
// GET /api/v1/ai/copilot/context
func (s *Server) handleAICopilotContext(w http.ResponseWriter, r *http.Request) {
	// 这段上下文会原样显示并直接进 AI 对话（genCopilotBrief）：态势原文、未决事件、待审批修复
	// 三块必须按**同一个**主机范围裁剪，否则就是把范围外主机的事件标题、主机名、修复剧本
	// 喂给只该看到自己那几台机器的人。此前只裁了未决事件列表，态势原文与待审批修复是全局的。
	can := s.requestHostScope(r)
	inScope := func(hostID string) bool {
		return can == nil || strings.TrimSpace(hostID) == "" || can(hostID)
	}
	duty, notable := s.buildDutyReportContextScoped(can)

	var open []map[string]any
	for _, inc := range s.incidents.List() {
		if inc.Status == "resolved" || !inScope(inc.HostID) {
			continue
		}
		open = append(open, map[string]any{
			"id": inc.ID, "title": inc.Title, "severity": inc.Severity,
			"type": inc.Type, "host": firstNonEmptyOrDash(inc.Hostname, inc.HostID),
			"status": inc.Status, "created_at": inc.CreatedAt,
		})
		if len(open) >= 12 {
			break
		}
	}

	var pendingRem []map[string]any
	for _, run := range s.remediation.Runs() {
		if run.Status != "pending_approval" || !inScope(run.HostID) {
			continue
		}
		pendingRem = append(pendingRem, map[string]any{
			"rule": run.RuleName, "playbook": run.PlaybookName,
			"host": run.Hostname, "alert": run.AlertType,
		})
		if len(pendingRem) >= 8 {
			break
		}
	}

	suggestions := []string{
		"用 AI 诊断最高优先级未决事件",
		"核对待审批自动修复是否可执行",
		"导入行业知识包（MySQL/PG/K8s/网络）补充技能",
		"对关键 SQL/PromQL 用 Assist 生成并只读验证",
	}
	if !notable && len(open) == 0 {
		suggestions = []string{"态势平稳：回顾昨日 AI 巡检与慢 SQL", "检查 MCP/数据源连通性", "更新值班通讯录与升级策略"}
	}

	var skillHints []map[string]any
	if s.pg != nil && len(open) > 0 {
		q := fmt.Sprintf("%s %s", open[0]["title"], open[0]["type"])
		if _, names, hits, _ := s.retrieveSkillsDetailed(q, 3); hits > 0 {
			for _, n := range names {
				skillHints = append(skillHints, map[string]any{"name": n})
			}
		}
	}

	packs, _ := listEmbeddedSkillPacks()

	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":        time.Now().Unix(),
		"notable":             notable,
		"duty_context":        duty,
		"open_incidents":      open,
		"pending_remediation": pendingRem,
		"skill_hints":         skillHints,
		"suggestions":         suggestions,
		"skill_packs":         packs,
		"assist_hint":         "可对未决事件一键打开诊断，或用 Assist task=generic 生成值班摘要",
	})
}

// streamChatWithFallback streams the primary model and, on a hard failure before
// any answer text reached the client, retries FallbackModels in order. It returns
// the model that produced the reply (primary or fallback) and the real error.
//
// Attempts never write error frames themselves. With sendDone=false (the
// orchestrated assist / diagnose paths) the caller writes the single error frame
// once every option — fallbacks and its own enable_thinking retry — is
// exhausted; with sendDone=true this function writes it before [DONE]. Before
// this, each failed attempt wrote its own error frame and returned nil: the
// client stopped at the first frame while the server went on streaming (and
// paying for) a fallback answer nobody saw, the thinking retry never triggered,
// and failed calls were booked as successful.
func (s *Server) streamChatWithFallback(ctx context.Context, w http.ResponseWriter, cfg AIConfig, messages []map[string]string, images []chatImage, sendDone bool, opts aiCallOpts) (string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	finish := func(reply, model string, err error) (string, string, error) {
		if sendDone {
			writeSSEErrorFrame(w, err)
			fmt.Fprint(w, "data: [DONE]\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		return reply, model, err
	}
	reply, streamed, err := streamChatAttempt(ctx, w, cfg, messages, images, opts)
	if err == nil && strings.TrimSpace(reply) != "" {
		return finish(reply, cfg.Model, nil)
	}
	if err == nil {
		err = errAIEmptyReply(cfg.Model)
	}
	// 部分正文已推给前端：此时换模型会把两份不同的回答拼进同一条流（落库内容也与屏幕上
	// 不一致），只能如实报错。客户端已断开时也不再换模型烧钱。
	if streamed > 0 || ctx.Err() != nil {
		return finish(reply, cfg.Model, err)
	}
	// 网关强制 enable_thinking=true 时，fallback 模型多半同样被拒；把这个错误优先交还给
	// 调用方，它的 enable_thinking 自动重试才能识别出来。
	var thinkErr error
	if thinkingParamForcedTrueError(err) {
		thinkErr = err
	}
	for _, model := range fallbackModelList(cfg) {
		retry := cfg
		retry.Model = model
		fmt.Fprintf(w, "data: {\"meta\":{\"fallback_model\":%s}}\n\n", jsonString(model))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		reply2, streamed2, err2 := streamChatAttempt(ctx, w, retry, messages, images, opts)
		if err2 == nil && strings.TrimSpace(reply2) != "" {
			return finish(reply2, model, nil)
		}
		if err2 == nil {
			err2 = errAIEmptyReply(model)
		}
		if thinkErr == nil && thinkingParamForcedTrueError(err2) {
			thinkErr = err2
		}
		err = err2
		if streamed2 > 0 || ctx.Err() != nil {
			return finish(reply2, model, err)
		}
	}
	if thinkErr != nil {
		err = thinkErr
	}
	return finish("", cfg.Model, err)
}
