package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ============================================================================
// 值班晨报（duty report）—— SRE 中枢的每日态势汇总闭环。
//
// 每天定时把当前运维态势（未决事件 / SLO 燃尽 / 待审批自动修复 / 最新 AI 巡检）汇总，交 AI
// 生成一份务实的值班晨报，推送到消息中心。态势平静（无任何需关注项）时跳过推送，不刷屏。
// 同一份态势汇总也供前端「生成值班晨报」按钮走 /ai/assist 流式查看，服务端/前端共用一处口径。
// ============================================================================

const dutyReportSystemPrompt = "你是 SRE 值班主管，正在给运维团队写一份值班晨报。请基于给定的运维态势，用简洁中文生成晨报：" +
	"① 开头一句话总体研判（今天要重点盯什么）；② 按优先级列出需处理事项（未决事件 / SLO 超标 / 待审批修复，" +
	"每项点明建议动作）；③ 若有 AI 巡检风险，点出关键项；④ 结尾一句值班提醒。控制在 300 字内，务实可执行、不客套、不臆造给定之外的信息。"

// buildDutyReportContext 汇总当前运维态势为可读文本。notable=false 表示一切平静
// （无未决事件 / 无 SLO 超标 / 无待审批修复 / 巡检无风险），定时任务据此跳过推送。
// 这是**全局视图**，只给 08:00 后台晨报用；请求路径一律走 buildDutyReportContextFor。
func (s *Server) buildDutyReportContext() (string, bool) {
	return s.buildDutyReportContextScoped(nil)
}

// buildDutyReportContextFor 按请求者的主机范围汇总态势（值班 Copilot / 「生成值班晨报」）。
//
// 这段文字会原样显示在页面上并喂进 AI：此前它是全局视图，被主机组/标签/主机授权限制住的
// operator / viewer 一打开 Copilot，就能看到全舰队每一起未决事件的标题与主机名、每一条待审批
// 自动修复的规则 / 剧本 / 主机——事件与修复列表接口上刚补好的主机范围授权在这里被绕开。
func (s *Server) buildDutyReportContextFor(r *http.Request) (string, bool) {
	return s.buildDutyReportContextScoped(s.requestHostScope(r))
}

// requestHostScope 返回请求者的主机授权判定；nil 表示不受限（管理员 / 未配置范围的账号）。
// 拿不到账号时按「拒绝一切主机」处理（fail closed）：只剩不绑定主机的平台级条目。
func (s *Server) requestHostScope(r *http.Request) func(hostID string) bool {
	u, ok := s.currentUser(r)
	if !ok {
		return func(string) bool { return false }
	}
	if roleRank(u.Role) >= roleRank(RoleAdmin) || !u.hostScopeRestricted() {
		return nil
	}
	return s.hostAccessFor(u)
}

// buildDutyReportContextScoped 是两者的共同实现。can==nil 为全局视图；否则只列出不绑定主机或
// 在范围内主机上的事件 / SLO / 修复，全局 AI 巡检只给计数、不给原文（原文按全舰队写成，会点名主机）。
func (s *Server) buildDutyReportContextScoped(can func(hostID string) bool) (string, bool) {
	var b strings.Builder
	notable := false
	inScope := func(hostID string) bool {
		return can == nil || strings.TrimSpace(hostID) == "" || can(hostID)
	}

	// 未决事件（open + acknowledged）
	var openIncs []Incident
	for _, inc := range s.incidents.List() {
		if inc.Status != "resolved" && inScope(inc.HostID) {
			openIncs = append(openIncs, inc)
		}
	}
	if len(openIncs) > 0 {
		notable = true
		fmt.Fprintf(&b, "【未决事件】共 %d 起：\n", len(openIncs))
		for i, inc := range openIncs {
			if i >= 10 {
				fmt.Fprintf(&b, "- …另有 %d 起未列出\n", len(openIncs)-10)
				break
			}
			fmt.Fprintf(&b, "- #%d [%s/%s] %s（主机 %s，状态 %s）\n",
				inc.ID, inc.Severity, inc.Type, trimLine(inc.Title, 80), inc.Hostname, inc.Status)
		}
	} else {
		b.WriteString("【未决事件】无\n")
	}

	// SLO 燃尽
	var breaching []SLOStatus
	for _, st := range s.slos.Evaluate() {
		if st.Enabled && st.Breaching && inScope(st.HostID) {
			breaching = append(breaching, st)
		}
	}
	if len(breaching) > 0 {
		notable = true
		fmt.Fprintf(&b, "\n【SLO 超标】共 %d 项：\n", len(breaching))
		for _, st := range breaching {
			fmt.Fprintf(&b, "- %s：SLI %.2f%% < 目标 %.2f%%，错误预算剩余 %.0f%%，燃尽率 %.2f\n",
				st.Name, st.SLI, st.Target, st.ErrorBudget, st.BurnRate)
		}
	}

	// 待审批自动修复
	var pending []RemediationRun
	for _, run := range s.remediation.Runs() {
		if run.Status == "pending_approval" && inScope(run.HostID) {
			pending = append(pending, run)
		}
	}
	if len(pending) > 0 {
		notable = true
		fmt.Fprintf(&b, "\n【待审批自动修复】共 %d 项：\n", len(pending))
		for i, run := range pending {
			if i >= 8 {
				break
			}
			fmt.Fprintf(&b, "- 规则「%s」→ 剧本「%s」（主机 %s，触发告警 %s）\n",
				run.RuleName, run.PlaybookName, run.Hostname, run.AlertType)
		}
	}

	// 最新 AI 巡检结论（Reports() 为最新在前）
	if reports := s.ai.Reports(); len(reports) > 0 {
		last := reports[0]
		crit, warn := 0, 0
		for _, f := range last.Findings {
			if f.Severity == "critical" {
				crit++
			} else if f.Severity == "warning" {
				warn++
			}
		}
		if can != nil {
			// 受限账号：巡检是全舰队视图，只给计数，不给会点名范围外主机的原文。
			fmt.Fprintf(&b, "\n【最新 AI 巡检（全局）】发现 %d 严重 / %d 警告（明细按主机授权不展示）\n", crit, warn)
		} else {
			if crit+warn > 0 {
				notable = true
			}
			fmt.Fprintf(&b, "\n【最新 AI 巡检】发现 %d 严重 / %d 警告：%s\n", crit, warn, trimLine(last.Summary, 200))
		}
	}

	return b.String(), notable
}

// buildWeeklyEffectReport 汇总近 7 天 SRE 闭环效果指标，供每周一早报使用。
// 无任何事件 / AI / 变更数据时返回 notable=false（跳过推送，避免空报告打扰）。
func (s *Server) buildWeeklyEffectReport() (string, bool) {
	eff := s.computeSREEffect(7)
	if eff.IncidentCount == 0 && eff.AIRunCount == 0 && eff.ChangeCount == 0 {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【近 7 天 SRE 效果】\n")
	fmt.Fprintf(&b, "- 事件 %d 起（已解决 %d），MTTR P50 %s / P75 %s，MTTA P50 %s\n",
		eff.IncidentCount, eff.ResolvedCount, humanSec(eff.MTTRP50Sec), humanSec(eff.MTTRP75Sec), humanSec(eff.MTTAP50Sec))
	fmt.Fprintf(&b, "- 闭环 %d 次（闭环率 %.1f%%），AI 验证通过率 %.1f%%（样本 %d）\n",
		eff.ClosedLoopCount, eff.ClosedLoopRate*100, eff.VerifyPassRate*100, eff.VerifySampleSize)
	// 评测通过率（他证）：对照 ground truth 的黄金集通过率，比自证的 VerifyPassRate 更可审计。
	if eff.EvalRunCount > 0 {
		fmt.Fprintf(&b, "- 黄金集评测通过率 %.1f%%（%d/%d 样本，评测集 %s，模型 %s）\n",
			eff.EvalPassRate*100, eff.EvalPassedCount, eff.EvalRunCount, eff.EvalSetVersion, eff.EvalModel)
	}
	fmt.Fprintf(&b, "- AI 运行 %d 次，采纳率 %.1f%%，Skill 命中 %d 次，记忆命中 %d 次\n",
		eff.AIRunCount, eff.AIAdoptionRate*100, eff.SkillHitRuns, eff.MemoryHitRuns)
	fmt.Fprintf(&b, "- 变更 %d 次，失败率 %.1f%%，告警噪音比 %.1f%%\n",
		eff.ChangeCount, eff.ChangeFailureRate*100, eff.AlertNoiseRatio*100)
	return b.String(), true
}

// humanSec 将秒数格式化为可读时长（<=0 显示为 -）。
func humanSec(sec int64) string {
	if sec <= 0 {
		return "-"
	}
	return (time.Duration(sec) * time.Second).Truncate(time.Second).String()
}

// generateDutyReport 汇总态势并调用 AI 生成晨报文本。返回 (晨报, 是否有值得关注的态势, error)。
func (s *Server) generateDutyReport() (string, bool, error) {
	ctx, notable := s.buildDutyReportContext()
	cfg := s.cfg.AIConfig()
	if !cfg.Enabled || cfg.Endpoint == "" || cfg.Model == "" {
		return "", notable, fmt.Errorf("AI 未配置或未启用")
	}
	report, err := aiCompleteBooked("duty_report", cfg, dutyReportSystemPrompt, "运维态势：\n"+ctx, aiCallOpts{})
	return report, notable, err
}

// durationUntilNext 返回从现在到下一个 hh:mm（服务器本地时间）的时长。
func durationUntilNext(hh, mm int) time.Duration {
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next.Sub(now)
}

// runDutyReportLoop 每天到点（默认 08:00 服务器本地时间）生成并推送值班晨报。
// AI 未启用或态势平静时跳过，避免无意义打扰；晨报同时沉淀为 RAG 记忆。
func (s *Server) runDutyReportLoop() {
	for {
		time.Sleep(durationUntilNext(8, 0))
		if c := s.cfg.AIConfig(); !c.Enabled {
			continue
		}
		report, notable, err := s.generateDutyReport()
		if err != nil || !notable || strings.TrimSpace(report) == "" {
			continue // 平静或失败：不推送
		}
		s.messages.push("ai", "info", "☕ 值班早报", trimLine(report, 400), "sre", "")
		if s.shouldRememberUnverifiedAIOutput() {
			go s.rememberAI("duty_report", "duty:daily", report)
		}
		// 每周一追加一份 SRE 效果周报，量化“AI 闭环 / 采纳 / 验证”等可证明价值。
		if time.Now().Weekday() == time.Monday {
			if weekly, ok := s.buildWeeklyEffectReport(); ok {
				s.messages.push("ai", "info", "📊 本周 SRE 效果周报", trimLine(weekly, 400), "sre", "")
				if s.shouldRememberUnverifiedAIOutput() {
					go s.rememberAI("weekly_effect", "effect:weekly", weekly)
				}
			}
			// 周一同步跑一次在线评测黄金集，把「验证通过率」从自证变成对照 ground truth 的他证。
			if evalSum, err := s.runWeeklyEval(); err != nil {
				slog.Warn("ai.eval weekly failed", "err", err)
			} else if evalSum.CaseCount > 0 {
				slog.Info("ai.eval weekly", "run", evalSum.RunID, "pass_rate", evalSum.PassRate, "cases", evalSum.CaseCount)
			}
		}
	}
}

// handleDutyContext 返回当前运维态势汇总，供前端「生成值班晨报」按钮走 /ai/assist 流式生成。
// GET /api/v1/ai/duty-context
func (s *Server) handleDutyContext(w http.ResponseWriter, r *http.Request) {
	ctx, notable := s.buildDutyReportContextFor(r)
	writeJSON(w, http.StatusOK, map[string]any{"context": ctx, "notable": notable})
}
