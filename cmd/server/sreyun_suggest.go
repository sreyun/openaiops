package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// sreyunCuratedSuggestN is the number of curated suggestion keys
// (sreyun.suggest.curated_1 … _N) present in every server locale file.
const sreyunCuratedSuggestN = 12

// handleSreyunSuggestions 返回「快捷问题 / 推荐 Prompt」池，供 AI 对话空态展示、用户一键提问。
// 结合当前实际状态（活跃告警 / 纳管主机 / 近期错误日志）生成动态建议 + 覆盖 Sreyun 各项
// 能力（主机 / 指标 / 日志 / 告警 / 诊断 / 巡检）的精选示例。前端随机取若干条展示并可「换一批」。
func (s *Server) handleSreyunSuggestions(w http.ResponseWriter, r *http.Request) {
	var dyn []string // 依据当前状态的动态建议（前端优先展示）
	now := time.Now().Unix()

	// 纳管主机：总数 / 在线数 / 取一个样例主机名（按调用方授权裁剪）
	hosts := s.filterHostsForUser(r, s.store.ListHosts())
	online := 0
	offlineSec := s.hostOfflineAfterSec() // 与 AI 上下文 / list_hosts 同一在线阈值
	var sampleHost string
	for _, h := range hosts {
		if hostOnlineAt(h, now, offlineSec) {
			online++
		}
		if sampleHost == "" && h.Hostname != "" {
			sampleHost = h.Hostname
		}
	}

	// 活跃告警（阈值告警 + 失败拨测）
	alertCount := 0
	if s.notifier != nil {
		alertCount += len(s.filterAlertsForUser(r, s.notifier.ActiveAlerts()))
	}
	if s.checks != nil {
		alertCount += len(s.filterAlertsForUser(r, s.checks.DownAlerts()))
	}
	if alertCount > 0 {
		dyn = append(dyn, Tr(r, "sreyun.suggest.alerts_root_cause", alertCount))
	}

	// 近 30 分钟错误日志：受限账号只统计其授权主机上的错误（其余信息均已按授权裁剪，这里不能例外）
	if s.logs != nil {
		var visible func(string) bool
		if u, ok := s.currentUser(r); ok && u.hostScopeRestricted() && roleRank(u.Role) < roleRank(RoleAdmin) {
			visible = s.hostAccessFor(u)
		}
		if errN := s.logs.errorCountVisible(now-1800, visible); errN > 0 {
			dyn = append(dyn, Tr(r, "sreyun.suggest.error_logs", errN))
		}
	}

	if sampleHost != "" {
		dyn = append(dyn, Tr(r, "sreyun.suggest.host_metrics", sampleHost))
	}
	if len(hosts) > 0 {
		dyn = append(dyn, Tr(r, "sreyun.suggest.fleet_summary", len(hosts), online))
	}

	// 精选能力示例（覆盖主机排障 + 看板/安全/导出等统一入口能力），按请求语言本地化
	curated := make([]string, 0, sreyunCuratedSuggestN)
	for i := 1; i <= sreyunCuratedSuggestN; i++ {
		curated = append(curated, Tr(r, fmt.Sprintf("sreyun.suggest.curated_%d", i)))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"dynamic": dyn,
		"curated": curated,
	})
}

// handleSreyunStatus reports SRE/AI readiness for operators and health probes.
// GET /api/v1/hermes/status
func (s *Server) handleSreyunStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.AIConfig()
	aiReady := cfg.Enabled && strings.TrimSpace(cfg.Endpoint) != "" && strings.TrimSpace(cfg.Model) != ""
	toolCount := 0
	if s.sreyun != nil {
		toolCount = s.sreyun.toolCount()
	}
	hosts := s.filterHostsForUser(r, s.store.ListHosts())
	alertN := 0
	if s.notifier != nil {
		alertN = len(s.filterAlertsForUser(r, s.notifier.ActiveAlerts()))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            s.sreyun != nil && aiReady,
		"engine":        s.sreyun != nil,
		"ai_enabled":    cfg.Enabled,
		"ai_ready":      aiReady,
		"model":         cfg.Model,
		"tools":         toolCount,
		"hosts_visible": len(hosts),
		"active_alerts": alertN,
		"request_id":    requestIDFrom(r),
		"pg":            s.pg != nil,
		"strict_security": strings.EqualFold(os.Getenv("AIOPS_STRICT_SECURITY"), "1") ||
			strings.EqualFold(os.Getenv("AIOPS_STRICT_SECURITY"), "true"),
		"secret_key": secretEncryptionEnabled(),
	})
}
