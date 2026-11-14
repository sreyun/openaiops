package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ---- 告警治理 HTTP 端点 ----

// handleGetGovernance 返回当前告警治理配置（静默/抑制/路由规则）。
func (s *Server) handleGetGovernance(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Governance())
}

// handleSetGovernance 整体替换告警治理配置（前端一次性提交全部规则）。
//
// 治理规则作用于**全平台**每一条告警通知：一条匹配全部的静默规则或无渠道路由，
// 就能让所有主机的告警悄无声息。受主机组/标签限制的账号只管得了自己那几台机器，
// 不能改这份全局配置（与全局变更窗口仅管理员可配同理）。
func (s *Server) handleSetGovernance(w http.ResponseWriter, r *http.Request) {
	if s.requestHostScope(r) != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "主机范围授权账号不能修改全局告警治理规则"})
		return
	}
	var g AlertGovernance
	if err := json.NewDecoder(r.Body).Decode(&g); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// 清洗：规整规则名，丢弃无名的空规则
	sil := g.SilenceRules[:0]
	for _, x := range g.SilenceRules {
		x.Name = strings.TrimSpace(x.Name)
		if x.Name != "" {
			sil = append(sil, x)
		}
	}
	g.SilenceRules = sil
	inh := g.InhibitRules[:0]
	for _, x := range g.InhibitRules {
		x.Name = strings.TrimSpace(x.Name)
		if x.Name != "" {
			inh = append(inh, x)
		}
	}
	g.InhibitRules = inh
	rts := g.Routes[:0]
	for _, x := range g.Routes {
		x.Name = strings.TrimSpace(x.Name)
		if x.Name == "" {
			continue
		}
		// 路由命中即「只发这些渠道」：启用的路由一个有效渠道都不选，命中的告警就
		// 一条也发不出去，而且不会有任何发送失败可供察觉。
		x.Channels = normalizeGovChannels(x.Channels)
		if x.Enabled && len(x.Channels) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "通知路由「" + x.Name + "」未选择任何有效渠道（feishu/dingtalk/email/webhook/sms/voicecall），命中的告警将无法送达"})
			return
		}
		rts = append(rts, x)
	}
	g.Routes = rts

	if err := s.cfg.SetGovernance(g); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info", Message: "更新告警治理规则（静默/抑制/路由）"})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
