package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// OSV CVE matching for host security scans.
//
// api.osv.dev 的 /v1/querybatch 只回每条漏洞的 {id, modified}，完整记录（摘要、别名、
// 严重度）要再按 GET /v1/vulns/{id} 取。原来直接拿 querybatch 的结果打分：summary、
// severity、database_specific 全是空的，于是**每一条 CVE 都被评为 MEDIUM**、标题和 CVE
// 字段显示的是 GHSA-… / UBUNTU-CVE-… 这类 OSV id；而且只查前 120 个软件包——一台
// Linux 主机通常有 500～2000 个包，大部分根本没被匹配。
//
// 现在：按 OSV 的批量上限分块发送（不再截在 120），跟随 next_page_token；对只有 id
// 的精简记录有界并发地补全详情（进程内按 id+modified 缓存），解析顶层 aliases /
// upstream、CVSS v2/v3 向量（按规范算基础分；v4 近似）与发行版自带的严重度。
// 配置的 osv_url 不以 /querybatch 结尾（自建镜像）时不做补全，镜像若直接返回完整
// 记录照常解析。
// ---------------------------------------------------------------------------

const (
	hostSecOSVBatchSize    = 1000 // OSV querybatch accepts up to 1000 queries per request
	hostSecOSVMaxPages     = 5    // next_page_token rounds per scan
	hostSecOSVHydrateMax   = 1500 // vuln records fetched per scan; the rest fall back to id-only
	hostSecOSVHydrateConc  = 8
	hostSecOSVCacheMax     = 20000
	hostSecOSVCacheTTL     = 24 * time.Hour
	hostSecOSVTitleMaxRune = 160
)

type osvQuery struct {
	Package   *osvPkg `json:"package,omitempty"`
	Version   string  `json:"version,omitempty"`
	PageToken string  `json:"page_token,omitempty"`
}

type osvPkg struct {
	Name      string `json:"name"`
	Ecosystem string `json:"ecosystem"`
}

type osvBatchReq struct {
	Queries []osvQuery `json:"queries"`
}

type osvSeverityEntry struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

type osvVuln struct {
	ID               string             `json:"id"`
	Modified         string             `json:"modified,omitempty"`
	Summary          string             `json:"summary"`
	Details          string             `json:"details,omitempty"`
	Aliases          []string           `json:"aliases,omitempty"`
	Upstream         []string           `json:"upstream,omitempty"`
	Severity         []osvSeverityEntry `json:"severity"`
	DatabaseSpecific map[string]any     `json:"database_specific"`
	Affected         []struct {
		EcosystemSpecific map[string]any `json:"ecosystem_specific,omitempty"`
		DatabaseSpecific  map[string]any `json:"database_specific,omitempty"`
	} `json:"affected,omitempty"`
}

type osvBatchResult struct {
	Results []struct {
		Vulns         []osvVuln `json:"vulns"`
		NextPageToken string    `json:"next_page_token,omitempty"`
	} `json:"results"`
}

// osvVulnInfo is the part of a vuln record a finding needs (also the cache value).
type osvVulnInfo struct {
	Title    string
	CVE      string
	Severity string
}

// minimal reports whether v is a querybatch-style stub ({id, modified} only).
func (v osvVuln) minimal() bool {
	return v.Summary == "" && v.Details == "" && len(v.Severity) == 0 && len(v.DatabaseSpecific) == 0 &&
		len(v.Aliases) == 0 && len(v.Upstream) == 0 && len(v.Affected) == 0
}

func (v osvVuln) info() osvVulnInfo {
	cve := osvPreferredCVE(v)
	title := strings.TrimSpace(v.Summary)
	if title == "" {
		title = firstSentence(v.Details, hostSecOSVTitleMaxRune)
	}
	if title == "" {
		title = cve
	}
	return osvVulnInfo{Title: title, CVE: cve, Severity: osvSeverity(v)}
}

var osvCVERe = regexp.MustCompile(`CVE-\d{4}-\d{4,}`)

// osvPreferredCVE picks the CVE number for display: top-level aliases, upstream,
// database_specific.cve_id, then a CVE embedded in the id (UBUNTU-CVE-…); else the id.
func osvPreferredCVE(v osvVuln) string {
	if strings.HasPrefix(v.ID, "CVE-") {
		return v.ID
	}
	for _, list := range [][]string{v.Aliases, v.Upstream, osvAliases(v)} {
		for _, a := range list {
			if strings.HasPrefix(strings.TrimSpace(a), "CVE-") {
				return strings.TrimSpace(a)
			}
		}
	}
	if m := osvCVERe.FindString(v.ID); m != "" {
		return m
	}
	return v.ID
}

func firstSentence(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.Index(s, ". "); i > 0 {
		s = s[:i+1]
	}
	if rs := []rune(s); len(rs) > maxRunes {
		s = string(rs[:maxRunes]) + "…"
	}
	return s
}

// osvAliases reads database_specific.cve_id (string or list).
func osvAliases(v osvVuln) []string {
	if v.DatabaseSpecific == nil {
		return nil
	}
	raw, ok := v.DatabaseSpecific["cve_id"]
	if !ok {
		return nil
	}
	switch t := raw.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// osvSeverity rates a vuln record as CRITICAL / HIGH / MEDIUM / MODERATE / LOW.
// Order: the database's own rating (GHSA etc.), the highest CVSS base score among
// the severity vectors, textual distro ratings (Ubuntu), then per-package
// ecosystem/database ratings (Debian urgency). MEDIUM when nothing is usable.
func osvSeverity(v osvVuln) string {
	if v.DatabaseSpecific != nil {
		if s, ok := v.DatabaseSpecific["severity"].(string); ok && strings.TrimSpace(s) != "" {
			if lv := textSeverity(s); lv != "" {
				return lv
			}
		}
	}
	best := -1.0
	text := ""
	for _, s := range v.Severity {
		if f, ok := cvssBaseScore(s.Score); ok {
			if f > best {
				best = f
			}
			continue
		}
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(s.Score), "%f", &f); err == nil && f >= 0 && f <= 10 {
			if f > best {
				best = f
			}
			continue
		}
		if t := textSeverity(s.Score); t != "" && sevRankText(t) > sevRankText(text) {
			text = t
		}
	}
	if best >= 0 {
		return scoreToSeverity(best)
	}
	if text != "" {
		return text
	}
	for _, a := range v.Affected {
		for _, m := range []map[string]any{a.EcosystemSpecific, a.DatabaseSpecific} {
			for _, k := range []string{"severity", "urgency"} {
				if s, ok := m[k].(string); ok {
					if t := textSeverity(s); t != "" && sevRankText(t) > sevRankText(text) {
						text = t
					}
				}
			}
		}
	}
	if text != "" {
		return text
	}
	return "MEDIUM"
}

// textSeverity maps vendor wording to a severity; "" when it carries no rating
// ("untriaged", "not yet assigned", …).
func textSeverity(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "CRITICAL":
		return "CRITICAL"
	case "HIGH", "IMPORTANT":
		return "HIGH"
	case "MEDIUM", "MODERATE":
		return "MEDIUM"
	case "LOW", "NEGLIGIBLE", "UNIMPORTANT", "MINOR":
		return "LOW"
	}
	return ""
}

func sevRankText(s string) int {
	switch s {
	case "CRITICAL":
		return 4
	case "HIGH":
		return 3
	case "MEDIUM", "MODERATE":
		return 2
	case "LOW":
		return 1
	}
	return 0
}

func scoreToSeverity(f float64) string {
	switch {
	case f >= 9:
		return "CRITICAL"
	case f >= 7:
		return "HIGH"
	case f >= 4:
		return "MEDIUM"
	default:
		return "LOW"
	}
}

// cvssBaseScore computes the base score of a CVSS v3.x or v2 vector. CVSS v4
// vectors are approximated with the v3 formula over their base metrics (AV/AC/AT/
// PR/UI and the vulnerable-system VC/VI/VA impacts) — close enough for ranking.
func cvssBaseScore(vector string) (float64, bool) {
	vector = strings.TrimSpace(vector)
	vector = strings.TrimSuffix(strings.TrimPrefix(vector, "("), ")")
	if vector == "" || !strings.Contains(vector, ":") || !strings.Contains(vector, "/") {
		return 0, false
	}
	m := map[string]string{}
	version := ""
	for _, part := range strings.Split(vector, "/") {
		k, val, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		k, val = strings.ToUpper(strings.TrimSpace(k)), strings.ToUpper(strings.TrimSpace(val))
		if k == "CVSS" {
			version = val
			continue
		}
		m[k] = val
	}
	switch {
	case strings.HasPrefix(version, "3"):
		return cvss3Score(m, false)
	case strings.HasPrefix(version, "4"):
		return cvss3Score(m, true)
	case version == "" && m["AU"] != "":
		return cvss2Score(m)
	}
	return 0, false
}

func cvss3Score(m map[string]string, v4 bool) (float64, bool) {
	av := map[string]float64{"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2}[m["AV"]]
	ac := map[string]float64{"L": 0.77, "H": 0.44}[m["AC"]]
	if v4 && m["AT"] == "P" {
		ac = 0.44 // attack requirements present ≈ high complexity
	}
	ui := map[string]float64{"N": 0.85, "R": 0.62, "P": 0.62, "A": 0.62}[m["UI"]]
	scope := m["S"]
	if v4 {
		scope = "U"
	}
	if av == 0 || ac == 0 || ui == 0 || (scope != "U" && scope != "C") {
		return 0, false
	}
	var pr float64
	switch m["PR"] {
	case "N":
		pr = 0.85
	case "L":
		pr = 0.62
		if scope == "C" {
			pr = 0.68
		}
	case "H":
		pr = 0.27
		if scope == "C" {
			pr = 0.5
		}
	default:
		return 0, false
	}
	cia := map[string]float64{"H": 0.56, "L": 0.22, "N": 0}
	ck, ik, ak := "C", "I", "A"
	if v4 {
		ck, ik, ak = "VC", "VI", "VA"
	}
	c, okC := cia[m[ck]]
	i, okI := cia[m[ik]]
	a, okA := cia[m[ak]]
	if !okC || !okI || !okA {
		return 0, false
	}
	iss := 1 - (1-c)*(1-i)*(1-a)
	var impact float64
	if scope == "U" {
		impact = 6.42 * iss
	} else {
		impact = 7.52*(iss-0.029) - 3.25*math.Pow(iss-0.02, 15)
	}
	if impact <= 0 {
		return 0, true
	}
	expl := 8.22 * av * ac * pr * ui
	base := impact + expl
	if scope == "C" {
		base *= 1.08
	}
	return cvssRoundUp(math.Min(base, 10)), true
}

// cvssRoundUp is the CVSS v3.1 Roundup (smallest one-decimal value >= x).
func cvssRoundUp(x float64) float64 {
	n := int64(math.Round(x * 100000))
	if n%10000 == 0 {
		return float64(n) / 100000
	}
	return float64(n/10000+1) / 10
}

func cvss2Score(m map[string]string) (float64, bool) {
	av := map[string]float64{"L": 0.395, "A": 0.646, "N": 1.0}[m["AV"]]
	ac := map[string]float64{"H": 0.35, "M": 0.61, "L": 0.71}[m["AC"]]
	au := map[string]float64{"M": 0.45, "S": 0.56, "N": 0.704}[m["AU"]]
	if av == 0 || ac == 0 || au == 0 {
		return 0, false
	}
	cia := map[string]float64{"N": 0, "P": 0.275, "C": 0.660}
	c, okC := cia[m["C"]]
	i, okI := cia[m["I"]]
	a, okA := cia[m["A"]]
	if !okC || !okI || !okA {
		return 0, false
	}
	impact := 10.41 * (1 - (1-c)*(1-i)*(1-a))
	if impact == 0 {
		return 0, true
	}
	expl := 20 * av * ac * au
	base := (0.6*impact + 0.4*expl - 1.5) * 1.176
	return math.Round(base*10) / 10, true
}

// --- vuln detail cache (process-wide, keyed by id; entry valid for its modified stamp) ---

type osvCacheEntry struct {
	modified string
	info     osvVulnInfo
	at       time.Time
}

var osvVulnCache = struct {
	sync.Mutex
	m map[string]osvCacheEntry
}{m: map[string]osvCacheEntry{}}

func osvCacheGet(id, modified string) (osvVulnInfo, bool) {
	osvVulnCache.Lock()
	defer osvVulnCache.Unlock()
	e, ok := osvVulnCache.m[id]
	if !ok || time.Since(e.at) > hostSecOSVCacheTTL {
		return osvVulnInfo{}, false
	}
	if modified != "" && e.modified != "" && modified != e.modified {
		return osvVulnInfo{}, false
	}
	return e.info, true
}

func osvCachePut(id, modified string, info osvVulnInfo) {
	osvVulnCache.Lock()
	defer osvVulnCache.Unlock()
	if len(osvVulnCache.m) >= hostSecOSVCacheMax {
		// 粗粒度淘汰：丢掉过期的；仍然满就整体清空（缓存只是省请求，丢了会重取）。
		for k, e := range osvVulnCache.m {
			if time.Since(e.at) > hostSecOSVCacheTTL {
				delete(osvVulnCache.m, k)
			}
		}
		if len(osvVulnCache.m) >= hostSecOSVCacheMax {
			osvVulnCache.m = map[string]osvCacheEntry{}
		}
	}
	osvVulnCache.m[id] = osvCacheEntry{modified: modified, info: info, at: time.Now()}
}

// osvVulnURLBase derives the GET /v1/vulns/ base from a querybatch URL; "" when
// the configured URL is not a querybatch endpoint (custom mirrors).
func osvVulnURLBase(batchURL string) string {
	u := strings.TrimRight(strings.TrimSpace(batchURL), "/")
	if !strings.HasSuffix(u, "/querybatch") {
		return ""
	}
	return strings.TrimSuffix(u, "querybatch") + "vulns/"
}

func osvPostBatch(ctx context.Context, client *http.Client, endpoint string, queries []osvQuery) (osvBatchResult, error) {
	var batch osvBatchResult
	body, _ := json.Marshal(osvBatchReq{Queries: queries})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return batch, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return batch, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 300 {
		return batch, fmt.Errorf("osv http %d: %s", resp.StatusCode, truncateRun(string(raw), 200))
	}
	if err := json.Unmarshal(raw, &batch); err != nil {
		return batch, err
	}
	return batch, nil
}

func osvFetchVuln(ctx context.Context, client *http.Client, base, id string) (osvVuln, error) {
	var v osvVuln
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+url.PathEscape(id), nil)
	if err != nil {
		return v, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return v, fmt.Errorf("osv vuln %s http %d", id, resp.StatusCode)
	}
	err = json.Unmarshal(raw, &v)
	return v, err
}

func queryOSVBatch(ctx context.Context, endpoint string, pkgs []hsAgentPkg, distro, pkgMgr string) ([]HostFinding, error) {
	if endpoint == "" {
		endpoint = defaultOSVURL
	}
	type pkgQuery struct {
		q   osvQuery
		pkg int // index into pkgs
	}
	var all []pkgQuery
	eligible := 0
	for i, p := range pkgs {
		eco, name := mapPkgEcosystem(p, distro, pkgMgr)
		ver := strings.TrimSpace(p.Version)
		if eco == "" || name == "" || ver == "" {
			continue
		}
		eligible++
		if len(all) < hostSecMaxPkgsOSV {
			all = append(all, pkgQuery{q: osvQuery{Package: &osvPkg{Name: name, Ecosystem: eco}, Version: ver}, pkg: i})
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	// SSRF: OSV URL is configurable — block cloud metadata / link-local.
	client := newGuardedHTTPClient(45 * time.Second)

	// vulns[i] collects every vuln reported for all[i] (across pages).
	vulns := make([][]osvVuln, len(all))
	type pending struct {
		idx   int
		token string
	}
	work := make([]pending, len(all))
	for i := range all {
		work[i] = pending{idx: i}
	}
	for round := 0; len(work) > 0 && round <= hostSecOSVMaxPages; round++ {
		var next []pending
		for start := 0; start < len(work); start += hostSecOSVBatchSize {
			end := min(start+hostSecOSVBatchSize, len(work))
			chunk := work[start:end]
			queries := make([]osvQuery, len(chunk))
			for j, p := range chunk {
				queries[j] = all[p.idx].q
				queries[j].PageToken = p.token
			}
			batch, err := osvPostBatch(ctx, client, endpoint, queries)
			if err != nil {
				if round == 0 && start == 0 {
					return nil, err // nothing matched at all: surface the failure
				}
				slog.Warn("host security OSV batch chunk failed", "err", err)
				continue
			}
			for j, res := range batch.Results {
				if j >= len(chunk) {
					break
				}
				idx := chunk[j].idx
				vulns[idx] = append(vulns[idx], res.Vulns...)
				if tok := strings.TrimSpace(res.NextPageToken); tok != "" {
					next = append(next, pending{idx: idx, token: tok})
				}
			}
		}
		work = next
	}

	infos := osvHydrate(ctx, client, osvVulnURLBase(endpoint), vulns)

	var findings []HostFinding
	for i, list := range vulns {
		p := pkgs[all[i].pkg]
		seen := map[string]bool{}
		for _, v := range list {
			if v.ID == "" || seen[v.ID] {
				continue
			}
			seen[v.ID] = true
			info, ok := infos[v.ID]
			if !ok {
				info = v.info()
			}
			findings = append(findings, HostFinding{
				Level:    severityToLevel(info.Severity),
				Category: "cve",
				ID:       v.ID + "@" + p.Name, // package-scoped so same CVE on different pkgs is distinct
				Title:    info.Title,
				Detail:   fmt.Sprintf("%s %s — %s", p.Name, p.Version, info.CVE),
				Suggest:  pkgUpgradeSuggest(pkgMgr, p.Name),
				Package:  p.Name,
				Version:  p.Version,
				CVE:      info.CVE,
				Severity: info.Severity,
			})
		}
	}
	if eligible > len(all) {
		findings = append(findings, HostFinding{
			Level: "info", Category: "cve", ID: "osv.coverage",
			Title:   fmt.Sprintf("OSV 仅匹配了前 %d 个软件包（共 %d 个）", len(all), eligible),
			Detail:  fmt.Sprintf("queried %d of %d packages", len(all), eligible),
			Suggest: "软件包数量超过单次扫描上限，其余软件包本次未做 CVE 匹配",
		})
	}
	return findings, nil
}

// osvHydrate resolves full details for querybatch stubs. Records that already carry
// details are converted directly; stubs are served from cache or fetched with
// bounded concurrency until the per-scan cap or the context runs out. Vulns left
// unresolved are simply absent from the result (callers fall back to the stub).
func osvHydrate(ctx context.Context, client *http.Client, base string, vulns [][]osvVuln) map[string]osvVulnInfo {
	out := map[string]osvVulnInfo{}
	type stub struct{ id, modified string }
	var todo []stub
	queued := map[string]bool{}
	for _, list := range vulns {
		for _, v := range list {
			if v.ID == "" {
				continue
			}
			if _, done := out[v.ID]; done || queued[v.ID] {
				continue
			}
			if !v.minimal() {
				out[v.ID] = v.info()
				continue
			}
			if info, ok := osvCacheGet(v.ID, v.Modified); ok {
				out[v.ID] = info
				continue
			}
			if base == "" || len(todo) >= hostSecOSVHydrateMax {
				continue
			}
			queued[v.ID] = true
			todo = append(todo, stub{v.ID, v.Modified})
		}
	}
	if len(todo) == 0 {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, hostSecOSVHydrateConc)
	for _, st := range todo {
		if ctx.Err() != nil {
			break
		}
		st := st
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			v, err := osvFetchVuln(ctx, client, base, st.id)
			if err != nil || v.ID == "" {
				return
			}
			info := v.info()
			mod := v.Modified
			if mod == "" {
				mod = st.modified
			}
			osvCachePut(st.id, mod, info)
			mu.Lock()
			out[st.id] = info
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}
