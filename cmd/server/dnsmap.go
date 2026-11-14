package main

// SNI/DNS 域名观测：接收 agent 上报的「目的 IP ↔ 真实域名」（来自明文 SNI 与 DNS 应答），
// 按主机缓存在内存里，供流量富化时把裸 IP 显示成用户实际访问的域名（如 api.openai.com）。
// agent 每 30s 重报，内存丢失可自愈，故不落 PG。带条数上限，防无界增长。

import (
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"aiops-monitor/shared"
)

type dnsObserved struct {
	domain string
	source string // "dns" | "sni"
	at     int64
}

type dnsMapStore struct {
	mu        sync.RWMutex
	byHost    map[string]map[string]dnsObserved // hostID → ip → 观测
	lastPrune int64                             // 上次清理长期不上报主机的时间
}

// dnsObservations 是包级单例（与 flowEnrich 同风格，无需塞进 Server）。
var dnsObservations = &dnsMapStore{byHost: map[string]map[string]dnsObserved{}}

const (
	dnsMapMaxPerHost = 20000            // 单主机 IP↔域名 上限
	dnsMapTTL        = int64(24 * 3600) // 观测有效期：CDN/云 IP 会被回收再分配，旧映射不能一直用
)

// put 合并一批观测到某主机。SNI 比 DNS 更贴近"用户实际请求的域名"，同 IP 有 SNI 时优先。
//
// 观测带有效期：原来条目永不过期、满 2 万条后新 IP 一律丢弃——繁忙主机跑几天就满了，
// 之后新目的地永远显示不出域名，被回收再分配的 IP 却一直挂着旧域名，直到重启。
// 现在过期条目不再参与查询，满了先清过期、再淘汰最旧的一成。
func (s *dnsMapStore) put(hostID string, entries []shared.DNSMapEntry) {
	if hostID == "" || len(entries) == 0 {
		return
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneHostsLocked(now)
	m := s.byHost[hostID]
	if m == nil {
		m = map[string]dnsObserved{}
		s.byHost[hostID] = m
	}
	for _, e := range entries {
		if e.IP == "" || e.Domain == "" {
			continue
		}
		cur, exists := m[e.IP]
		// 仍有效的 SNI 观测不被 DNS 覆盖；否则更新。
		if exists && now-cur.at <= dnsMapTTL && cur.source == "sni" && e.Source != "sni" {
			continue
		}
		if !exists && len(m) >= dnsMapMaxPerHost {
			evictDNSObservations(m, now)
			if len(m) >= dnsMapMaxPerHost {
				continue
			}
		}
		m[e.IP] = dnsObserved{domain: e.Domain, source: e.Source, at: now}
	}
}

// evictDNSObservations frees room in a full per-host map: expired entries first,
// then the oldest tenth.
func evictDNSObservations(m map[string]dnsObserved, now int64) {
	for ip, o := range m {
		if now-o.at > dnsMapTTL {
			delete(m, ip)
		}
	}
	if len(m) < dnsMapMaxPerHost {
		return
	}
	ats := make([]int64, 0, len(m))
	for _, o := range m {
		ats = append(ats, o.at)
	}
	sort.Slice(ats, func(i, j int) bool { return ats[i] < ats[j] })
	quota := len(ats)/10 + 1
	cut := ats[quota-1]
	for ip, o := range m { // 时间戳相同的条目很多时，按配额截止，不会整张表一起清空
		if quota == 0 {
			break
		}
		if o.at <= cut {
			delete(m, ip)
			quota--
		}
	}
}

// pruneHostsLocked drops, at most once an hour, hosts none of whose
// observations is still valid (agent gone or SNI/DNS capture switched off).
func (s *dnsMapStore) pruneHostsLocked(now int64) {
	if now-s.lastPrune < 3600 {
		return
	}
	s.lastPrune = now
	for host, m := range s.byHost {
		live := false
		for _, o := range m {
			if now-o.at <= dnsMapTTL {
				live = true
				break
			}
		}
		if !live {
			delete(s.byHost, host)
		}
	}
}

// removeHost forgets every observation of one host (host deleted).
func (s *dnsMapStore) removeHost(hostID string) {
	if s == nil || hostID == "" {
		return
	}
	s.mu.Lock()
	delete(s.byHost, hostID)
	s.mu.Unlock()
}

// lookup 查某主机某目的 IP 观测到的域名（过期观测视为没有）。
func (s *dnsMapStore) lookup(hostID, ip string) (string, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m := s.byHost[hostID]; m != nil {
		if o, ok := m[ip]; ok && time.Now().Unix()-o.at <= dnsMapTTL {
			return o.domain, o.source, true
		}
	}
	return "", "", false
}

// handleAgentDNSMap 接收 agent 上报的域名观测（指纹校验，与其它 agent ingest 一致）。
func (s *Server) handleAgentDNSMap(w http.ResponseWriter, r *http.Request) {
	var rep shared.DNSMapReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if rep.HostID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "host_id required"})
		return
	}
	fp := r.Header.Get("X-Agent-Fingerprint")
	if fp == "" {
		fp = r.URL.Query().Get("fp")
	}
	if !s.forwardFingerprintOKByHost(rep.HostID, fp) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "fingerprint mismatch"})
		return
	}
	dnsObservations.put(rep.HostID, rep.Entries)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
