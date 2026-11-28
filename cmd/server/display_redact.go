package main

import (
	"regexp"
	"sort"
	"strings"
)

var (
	hermesWordRe = regexp.MustCompile(`(?i)\bhermes(?:\s+agent)?\b`)
	// Candidate host IDs / shortIDs: 8–32 hex chars (case-insensitive). Only tokens
	// that resolve to a known host, or have the full host-ID shape, are rewritten
	// (see redactHostIDToken); everything else — PIDs, byte counts, timestamps,
	// container / pod hashes — is left as written.
	hostIDHexRe = regexp.MustCompile(`\b[0-9a-fA-F]{8,32}\b`)
)

// hostIDLen is the length of agent-generated host IDs (16 random bytes, hex).
const hostIDLen = 32

// looksLikeOrphanHostID reports whether an unknown hex token has the shape of a
// full host ID (32 hex chars with at least one a–f letter, as 16 random bytes
// always practically do): the ID of a host that has since been deleted, which
// should not surface raw. Shorter tokens are not touched — a blanket "8+ hex
// digits" scrub replaced decimal numbers, PIDs, container IDs and K8s pod hashes
// in AI answers and audit lines with 「未知主机」.
func looksLikeOrphanHostID(tok string) bool {
	if len(tok) != hostIDLen {
		return false
	}
	return strings.ContainsAny(tok, "abcdefABCDEF")
}

// hostRedactIndex is the per-request lookup state for host-ID redaction.
type hostRedactIndex struct {
	labels   map[string]string
	hexByLen []string // all-hex IDs, longest first: replace full IDs before their prefixes
	otherIDs []string // IDs with non-hex characters (legacy / custom), longest first
	lex      []string // lexicographic: prefix lookup for truncated IDs
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// longestHexRun returns the length of the longest run of hex characters in s.
func longestHexRun(s string) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}

func newHostRedactIndex(idToLabel map[string]string) *hostRedactIndex {
	ix := &hostRedactIndex{labels: idToLabel}
	for _, id := range sortedRedactIDs(idToLabel) {
		if id == "" {
			continue
		}
		if isHexString(id) {
			ix.hexByLen = append(ix.hexByLen, id)
		} else {
			ix.otherIDs = append(ix.otherIDs, id)
		}
	}
	if len(ix.hexByLen) > 0 {
		ix.lex = append([]string(nil), ix.hexByLen...)
		sort.Strings(ix.lex)
	}
	return ix
}

// prefixLabel returns the label of a known host whose ID starts with tok.
func (ix *hostRedactIndex) prefixLabel(tok string) (string, bool) {
	if ix == nil || len(tok) < 8 || len(ix.lex) == 0 {
		return "", false
	}
	i := sort.SearchStrings(ix.lex, tok)
	if i < len(ix.lex) && strings.HasPrefix(ix.lex[i], tok) {
		return ix.labels[ix.lex[i]], true
	}
	return "", false
}

// redactHostIDToken maps one leftover hex token: known ID / prefix → label,
// orphan full-length host ID → placeholder, anything else unchanged.
func (ix *hostRedactIndex) redactHostIDToken(tok string) string {
	if ix != nil {
		if lab, ok := ix.labels[tok]; ok {
			return lab
		}
		if lab, ok := ix.prefixLabel(tok); ok {
			return lab
		}
	}
	if looksLikeOrphanHostID(tok) {
		return "未知主机"
	}
	return tok
}

// hostDisplayLabel returns "hostname (ip)" for user-facing UI. Never returns a raw host ID.
func hostDisplayLabel(hostname, ip, id string) string {
	name := strings.TrimSpace(hostname)
	addr := strings.TrimSpace(ip)
	switch {
	case name != "" && addr != "":
		return name + " (" + addr + ")"
	case name != "":
		return name
	case addr != "":
		return addr
	default:
		_ = id // intentionally unused — never expose raw id
		return "未知主机"
	}
}

// hostDisplayLabelFromHost formats a *Host for UI.
func hostDisplayLabelFromHost(h *Host) string {
	if h == nil {
		return "未知主机"
	}
	return hostDisplayLabel(h.Hostname, h.IP, h.ID)
}

// buildHostLabelMap builds id → display label for redaction.
func (s *Server) buildHostLabelMap() map[string]string {
	out := map[string]string{}
	if s == nil || s.store == nil {
		return out
	}
	for _, h := range s.store.ListHosts() {
		if h == nil || h.ID == "" {
			continue
		}
		out[h.ID] = hostDisplayLabelFromHost(h)
	}
	return out
}

// redactUserFacingText replaces agent branding and known host IDs for end-user copy.
// Batch callers should build a hostRedactIndex once (see activityRedactor).
func redactUserFacingText(text string, idToLabel map[string]string) string {
	if text == "" {
		return text
	}
	// The index (two sorts of every host ID) is only needed when the text holds a
	// hex token at all; the AI stream calls this once per delta.
	if !hostIDHexRe.MatchString(text) {
		return redactBranding(text)
	}
	return newHostRedactIndex(idToLabel).redact(text)
}

// sortedRedactIDs 把主机 ID 按长度降序排好（先替换长的，避免前缀误伤）。
// 单独拆出来是为了让批量调用方（活动日志一次上千条）只排一次序。
func sortedRedactIDs(idToLabel map[string]string) []string {
	if len(idToLabel) == 0 {
		return nil
	}
	ids := make([]string, 0, len(idToLabel))
	for id := range idToLabel {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return len(ids[i]) > len(ids[j]) })
	return ids
}

// redactBranding rewrites the internal agent brand in user-facing text.
func redactBranding(text string) string {
	t := hermesWordRe.ReplaceAllString(text, "智能运维服务")
	t = strings.ReplaceAll(t, "hermes_auto_approve", "ai_auto_approve")
	t = strings.ReplaceAll(t, "reason=hermes_auto_approve", "reason=ai_auto_approve")
	t = strings.ReplaceAll(t, "hermes_enabled", "ai_agent_enabled")
	t = strings.ReplaceAll(t, "hermes_terminal_enabled", "ai_terminal_enabled")
	t = strings.ReplaceAll(t, "Hermes", "智能运维服务")
	t = strings.ReplaceAll(t, "HERMES", "智能运维服务")
	return t
}

// redact is the body of redactUserFacingText for a prebuilt index.
//
// 只有正文里真的出现了疑似主机 ID 的十六进制串才走逐 ID 替换：绝大多数活动日志
// 行根本不含主机 ID，原来却对每一行都跑 2 × 主机数 次 strings.ReplaceAll——
// 1000 行 × 5000 台就是一千万次整行扫描，每次 GET /activity 都来一遍。
func (ix *hostRedactIndex) redact(text string) string {
	if text == "" {
		return text
	}
	t := redactBranding(text)
	if !hostIDHexRe.MatchString(t) {
		return t
	}
	if ix != nil {
		// A hex ID can only occur inside a hex run at least as long as itself, so a
		// line whose longest run is a 10-digit timestamp skips every 32-char ID
		// without scanning the line for each of them.
		run := longestHexRun(t)
		for _, id := range ix.hexByLen {
			// Hex IDs shorter than a shortID would match inside ordinary numbers.
			if len(id) >= 8 && len(id) <= run {
				t = strings.ReplaceAll(t, id, ix.labels[id])
			}
		}
		for _, id := range ix.otherIDs {
			t = strings.ReplaceAll(t, id, ix.labels[id])
		}
	}
	// Leftovers, as whole tokens: shortIDs (first 8 chars — common in historical
	// audit lines) and other truncations of known IDs, plus orphan full-length IDs.
	// Short forms are no longer replaced as raw substrings, which also rewrote the
	// matching 8 characters inside unrelated container IDs and hashes.
	return hostIDHexRe.ReplaceAllStringFunc(t, ix.redactHostIDToken)
}

// hostLabelForID resolves a host id to "hostname (ip)" for user-facing audit/UI.
func (s *Server) hostLabelForID(hostID string) string {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return "未知主机"
	}
	if s != nil && s.store != nil {
		if h, ok := s.store.GetHost(hostID); ok && h != nil {
			return hostDisplayLabelFromHost(h)
		}
	}
	return "未知主机"
}

// activityRedactor 是一次请求内复用的脱敏上下文：ID → 标签、按长度排好的 ID 列表、
// 以及主机名/标签 → 标签的反查表。
//
// 原来的按条脱敏对**每一条**日志：重排一次全部主机 ID，且 Host 字段是裸主机名
// （最常见的情况）时再 ListHosts 复制全部主机线性找一遍——1000 条 × 5000 台。
// 那条按条入口已随本次重构删除，调用方一律先建 redactor 再逐条 sanitize。
type activityRedactor struct {
	labels map[string]string
	ix     *hostRedactIndex
	byName map[string]string
}

func (s *Server) newActivityRedactor(idToLabel map[string]string) *activityRedactor {
	rd := &activityRedactor{labels: idToLabel, ix: newHostRedactIndex(idToLabel), byName: map[string]string{}}
	if s != nil && s.store != nil {
		for _, h := range s.store.ListHosts() {
			if h == nil {
				continue
			}
			lab := hostDisplayLabelFromHost(h)
			if h.Hostname != "" {
				if _, dup := rd.byName[h.Hostname]; !dup {
					rd.byName[h.Hostname] = lab
				}
			}
			rd.byName[lab] = lab
		}
	}
	return rd
}

func (rd *activityRedactor) sanitize(e LogEntry) LogEntry {
	e.Message = rd.ix.redact(e.Message)
	if e.Host != "" {
		if lab, ok := rd.labels[e.Host]; ok {
			e.Host = lab
		} else if lab, ok := rd.byName[e.Host]; ok {
			// Host may already be a bare hostname — enrich with IP when possible.
			e.Host = lab
		}
	}
	if e.Username == "" && e.Actor != "" && !looksLikeIPAddr(e.Actor) {
		e.Username = e.Actor
	}
	return e
}

// (h *SreyunCore) hostLabelForID resolves a host_id to a safe display label.
func (h *SreyunCore) hostLabelForID(hostID string) string {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return "未知主机"
	}
	if h != nil && h.s != nil && h.s.store != nil {
		if hh, ok := h.s.store.GetHost(hostID); ok && hh != nil {
			return hostDisplayLabelFromHost(hh)
		}
	}
	return "未知主机"
}
