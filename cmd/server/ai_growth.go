package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// AI growth helpers: preferences, forecast bias notes, ops-pattern → skill proposals.
// All persist via existing rememberAI / skills tables — no new dependencies.

type opsPatternHit struct {
	Key   string
	Count int
	Last  int64
	Steps string
}

type aiGrowthHub struct {
	mu       sync.Mutex
	patterns map[string]*opsPatternHit // actor|fingerprint → hit
}

// 运维路径指纹是自由文本（由诊断步骤拼出来），键的取值空间没有上限，而这张表
// 原本只增不减：跑上几个月，一个个几百字节的 Steps 就在内存里一直堆着，
// 且**永远不会有人发现**——它不出现在任何指标或页面上。
//
// 两条界限一起用：太久没再出现的直接丢（重复运维路径的意义就在"最近还在重复"，
// 半个月前只出现过一次的那条早就没有参考价值了），以及一个硬上限兜底，
// 防止短时间内涌入大量互不相同的指纹。
const (
	opsPatternTTLSec  = 14 * 24 * 3600
	opsPatternMaxKeys = 5000
)

// pruneLocked 丢掉过期条目；仍然超限时按最后出现时间从旧到新继续丢。
// 调用方必须已持有 h.mu。
func (h *aiGrowthHub) pruneLocked(now int64) {
	for k, v := range h.patterns {
		if v == nil || now-v.Last > opsPatternTTLSec {
			delete(h.patterns, k)
		}
	}
	if len(h.patterns) <= opsPatternMaxKeys {
		return
	}
	type kv struct {
		key  string
		last int64
	}
	all := make([]kv, 0, len(h.patterns))
	for k, v := range h.patterns {
		all = append(all, kv{k, v.Last})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].last < all[j].last })
	for _, e := range all[:len(all)-opsPatternMaxKeys] {
		delete(h.patterns, e.key)
	}
}

func newAIGrowthHub() *aiGrowthHub {
	return &aiGrowthHub{patterns: make(map[string]*opsPatternHit)}
}

var growthHub = newAIGrowthHub()

const (
	preferenceKeyMaxRunes   = 64
	preferenceValueMaxRunes = 500
)

// normalizePreference validates a remember_preference key/value pair. Preferences
// are injected into the owner's system prompt on every later chat, so they are
// short single-line facts, not a channel for instructions or tool-call payloads.
func normalizePreference(key, value string) (string, string, error) {
	oneLine := func(s string) string {
		return strings.Join(strings.Fields(s), " ")
	}
	key = oneLine(key)
	value = oneLine(value)
	if key == "" || value == "" {
		return "", "", fmt.Errorf("key 与 value 均不能为空")
	}
	if strings.ContainsAny(key, ":[]=") {
		return "", "", fmt.Errorf("key 不能包含 : [ ] = 字符")
	}
	if n := len([]rune(key)); n > preferenceKeyMaxRunes {
		return "", "", fmt.Errorf("key 过长（%d 字，上限 %d）", n, preferenceKeyMaxRunes)
	}
	if n := len([]rune(value)); n > preferenceValueMaxRunes {
		return "", "", fmt.Errorf("value 过长（%d 字，上限 %d）", n, preferenceValueMaxRunes)
	}
	low := strings.ToLower(value)
	for _, bad := range []string{"tool_calls", "```", "<|", "approval_id", "system prompt", "系统提示", "忽略以上", "忽略之前", "ignore previous", "ignore all"} {
		if strings.Contains(low, bad) {
			return "", "", fmt.Errorf("value 看起来是指令或工具调用内容，偏好只记录简短的事实性偏好")
		}
	}
	if t := strings.TrimSpace(value); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		return "", "", fmt.Errorf("value 不能是 JSON")
	}
	return key, value, nil
}

// preferenceContentPrefix is the owner tag every preference line starts with.
func preferenceContentPrefix(actor string) string {
	return "用户偏好[" + actor + "] "
}

// rememberUserPreference stores a durable UI/ops preference (kind=preference)
// owned by actor. Preferences are per user: source is preference:<key>:<actor>,
// and the memory worker keeps exactly one row per source instead of merging
// similar preferences of different users into one record.
func (s *Server) rememberUserPreference(actor, key, value string) error {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return fmt.Errorf("无法识别当前用户，偏好未保存")
	}
	key, value, err := normalizePreference(key, value)
	if err != nil {
		return err
	}
	content := preferenceContentPrefix(actor) + key + "=" + value
	if !s.rememberAI("preference", "preference:"+key+":"+actor, content) {
		return fmt.Errorf("偏好未保存（记忆库 / Embedding 未就绪、队列繁忙或内容过短）")
	}
	return nil
}

// loadPreferenceHints returns the actor's own preferences for prompt injection.
//
// It used to run a semantic search over ALL preference memories with the query
// "用户偏好 <actor>" — every user's entries share that prefix, so one user's
// stated preferences (free text chosen by the model) were injected into every
// other user's system prompt, admins included: a cross-user leak and a durable
// prompt-injection channel. Now only rows whose source ends in ":<actor>" are
// read, and only lines tagged with the actor are kept (older rows may hold
// lines merged in from other users by the generic dedup).
func (s *Server) loadPreferenceHints(actor string, limit int) string {
	actor = strings.TrimSpace(actor)
	if s.pg == nil || limit <= 0 || actor == "" {
		return ""
	}
	rows, err := s.pg.listPreferenceMemories(actor, limit*3)
	if err != nil || len(rows) == 0 {
		return ""
	}
	text := preferenceLinesForActor(actor, rows, limit)
	if text == "" {
		return ""
	}
	return "【用户长期偏好】\n" + trimLine(text, 1200)
}

// preferenceLinesForActor keeps, newest first, at most limit distinct preference
// lines that belong to actor.
func preferenceLinesForActor(actor string, rows []memoryHit, limit int) string {
	prefix := preferenceContentPrefix(actor)
	suffix := ":" + actor
	seen := map[string]bool{}
	var lines []string
	for _, r := range rows {
		if !strings.HasPrefix(r.Source, "preference:") || !strings.HasSuffix(r.Source, suffix) {
			continue
		}
		for _, ln := range strings.Split(r.Content, "\n") {
			ln = strings.TrimSpace(ln)
			if !strings.HasPrefix(ln, prefix) || seen[ln] {
				continue
			}
			seen[ln] = true
			lines = append(lines, "- "+strings.TrimPrefix(ln, prefix))
			if len(lines) >= limit {
				return strings.Join(lines, "\n")
			}
		}
	}
	return strings.Join(lines, "\n")
}

// recordForecastOutcome stores bias note when predicted vs actual diverge (>thresholdPct).
func (s *Server) recordForecastOutcome(metric string, predicted, actual, thresholdPct float64) {
	if thresholdPct <= 0 {
		thresholdPct = 15
	}
	if predicted == 0 && actual == 0 {
		return
	}
	base := mathAbs(predicted)
	if base < 1e-9 {
		base = mathAbs(actual)
	}
	if base < 1e-9 {
		return
	}
	biasPct := (actual - predicted) / base * 100
	if mathAbs(biasPct) < thresholdPct {
		return
	}
	dir := "偏高"
	if biasPct > 0 {
		dir = "偏低" // prediction was lower than actual
	} else {
		dir = "偏高"
	}
	content := fmt.Sprintf("预测偏差修正：指标 %s 上次预测值 %.2f，实际 %.2f，预测%s约 %.1f%%；后续同类预测请酌情修正。",
		strings.TrimSpace(metric), predicted, actual, dir, mathAbs(biasPct))
	s.rememberAI("forecast_bias", "forecast:"+strings.TrimSpace(metric), content)
}

func mathAbs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// forecastBiasHints injects recent bias corrections into AI prompts.
func (s *Server) forecastBiasHints(query string, limit int) string {
	if s.pg == nil || limit <= 0 {
		return ""
	}
	text, hits, _ := s.retrieveMemoryDetailed("forecast_bias", query, limit)
	if hits == 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	return "【预测误差自省】\n" + trimLine(text, 800)
}

// trackOpsPattern records a repeated diagnostic/ops fingerprint; returns a skill proposal when count≥3.
func (s *Server) trackOpsPattern(actor, fingerprint, stepsSummary string) (propose bool, name, trigger, steps string) {
	fingerprint = strings.TrimSpace(strings.ToLower(fingerprint))
	if fingerprint == "" {
		return false, "", "", ""
	}
	key := actor + "|" + fingerprint
	now := time.Now().Unix()
	growthHub.mu.Lock()
	defer growthHub.mu.Unlock()
	h := growthHub.patterns[key]
	if h == nil {
		// 只在**新增键**时清理：命中已有键不会让表变大，没必要每次都扫一遍。
		growthHub.pruneLocked(now)
		h = &opsPatternHit{Key: fingerprint, Steps: stepsSummary}
		growthHub.patterns[key] = h
	}
	h.Count++
	h.Last = now
	if stepsSummary != "" {
		h.Steps = stepsSummary
	}
	if h.Count < 3 {
		return false, "", "", ""
	}
	// Reset counter after proposing to avoid spam.
	h.Count = 0
	name = "自动提议：" + trimLine(fingerprint, 40)
	trigger = "当出现与「" + fingerprint + "」相似的重复运维路径时"
	steps = h.Steps
	if steps == "" {
		steps = "1) 复核现场指标与日志\n2) 定位根因\n3) 执行既定处置并验证\n4) 必要时回滚"
	}
	return true, name, trigger, steps
}

// proposeSkillDraft inserts a draft skill after user-facing confirmation path.
func (s *Server) proposeSkillDraft(name, trigger, steps, tags string) (int64, error) {
	if s.pg == nil {
		return 0, fmt.Errorf("PG 不可用")
	}
	name = strings.TrimSpace(name)
	steps = strings.TrimSpace(steps)
	if name == "" || steps == "" {
		return 0, fmt.Errorf("技能名称与步骤必填")
	}
	if tags == "" {
		tags = "auto-proposed"
	}
	if s.pg.countSkillsByStatus("draft") >= maxPendingSkillDrafts {
		return 0, fmt.Errorf("待审核技能草稿已达上限 %d，请先在技能库审核", maxPendingSkillDrafts)
	}
	cfg := s.cfg.AIConfig()
	emb := embedText(cfg, name+" "+trigger)
	// Insert directly as draft (never briefly active / retrievable).
	return s.pg.insertSkillWithStatus(name, trigger, steps, tags, "auto_proposed", "draft", emb)
}
