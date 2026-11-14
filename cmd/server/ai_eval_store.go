package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

// persistEvalRun 把一次评测汇总落库 ai_eval_runs（供周报/对账引用「他证通过率」）。
func (p *pgStore) persistEvalRun(s evalRunSummary) {
	if p == nil || p.db == nil {
		return
	}
	detail, _ := json.Marshal(s)
	_, err := p.db.Exec(`
INSERT INTO ai_eval_runs(
  id, ts, model, mode, eval_set_version, case_count, passed_count,
  pass_rate, root_cause_hit_rate, action_accept_rate, verify_agreement, detail
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		s.RunID, time.Now().Unix(), s.Model, s.Mode, s.EvalSetVersion, s.CaseCount, s.PassedCount,
		s.PassRate, s.RootCauseHitRate, s.ActionAcceptRate, s.VerifyAgreement, detail)
	if err != nil {
		slog.Warn("PG 写入 AI 评测结果失败", "err", err)
	}
}

// latestEvalRun 返回最近一次评测汇总（若存在）。空 RunID 表示从未跑过评测。
func (p *pgStore) latestEvalRun() (evalRunSummary, error) {
	var s evalRunSummary
	if p == nil || p.db == nil {
		return s, nil
	}
	var detail []byte
	err := p.db.QueryRow(`
SELECT id, ts, model, mode, eval_set_version, case_count, passed_count,
       pass_rate, root_cause_hit_rate, action_accept_rate, verify_agreement, detail
FROM ai_eval_runs ORDER BY ts DESC LIMIT 1`).
		Scan(&s.RunID, &s.Ts, &s.Model, &s.Mode, &s.EvalSetVersion, &s.CaseCount, &s.PassedCount,
			&s.PassRate, &s.RootCauseHitRate, &s.ActionAcceptRate, &s.VerifyAgreement, &detail)
	if err != nil {
		if err == sql.ErrNoRows {
			return s, nil
		}
		return s, err
	}
	return s, nil
}

// onlineEvalLLM 是真实 provider 评测的 LLM 调用：非流式，按 task "eval" 记入 AI 调用账本
// （含 usage 槽位，评测的成本在用量统计里可见）。它把 evalCase 的 task 作为诊断任务分派，但固定
// 走诊断 prompt——评测只看「根因命中」而非具体任务路由，保证评测与任务无关、可跨模型对比。
// 实际调用的模型就是 cfg.Model：调用方须先把要评测的模型写进 cfg。
func (s *Server) onlineEvalLLM(cfg AIConfig) evalLLMFunc {
	return func(_ context.Context, system, user string) (string, error) {
		return aiCompleteBooked("eval", cfg, system, user, aiCallOpts{})
	}
}

// weeklyEvalConfig 返回每周在线评测实际使用的配置：配置了 cheap_model 时用它控制成本。
// 评测汇总里记录的模型必须就是这里发给 provider 的模型——此前汇总写 cheap_model，调用却
// 仍走主模型，「通过率」被记到一个根本没评测过的模型名下。
func weeklyEvalConfig(cfg AIConfig) AIConfig {
	if cheap := strings.TrimSpace(cfg.CheapModel); cheap != "" {
		cfg.Model = cheap
	}
	return cfg
}

// runWeeklyEval 每周一与周报一起跑在线评测（走 cheap_model 控制成本），结果落库。
// 由 runDutyReportLoop 的周一分支调用。返回最新汇总。
func (s *Server) runWeeklyEval() (evalRunSummary, error) {
	evalCfg := weeklyEvalConfig(s.cfg.AIConfig())
	model := evalCfg.Model
	sum, err := runEvalSet(context.Background(), model, "online", s.onlineEvalLLM(evalCfg))
	if err != nil {
		return sum, err
	}
	if s.pg != nil {
		s.pg.persistEvalRun(sum)
		slog.Info("ai.eval online", "run", sum.RunID, "pass_rate", sum.PassRate,
			"cases", sum.CaseCount, "model", model)
	}
	return sum, nil
}
