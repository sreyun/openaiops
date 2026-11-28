package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AuditExportConfig controls optional SIEM/SOC forwarding of operation audit entries.
type AuditExportConfig struct {
	Enabled    bool     `json:"enabled"`
	WebhookURL string   `json:"webhook_url,omitempty"`
	SyslogAddr string   `json:"syslog_addr,omitempty"` // host:port UDP
	Format     string   `json:"format,omitempty"`      // json | cef
	Kinds      []string `json:"kinds,omitempty"`       // optional allow-list of LogEntry.Kind
	MinLevel   string   `json:"min_level,omitempty"`   // info | warning | critical
}

func (cs *ConfigStore) AuditExport() AuditExportConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	c := cs.cfg.AuditExport
	if c.Kinds != nil {
		c.Kinds = append([]string(nil), c.Kinds...)
	}
	return c
}

func (cs *ConfigStore) SetAuditExport(c AuditExportConfig) error {
	cs.mu.Lock()
	c.Format = strings.ToLower(strings.TrimSpace(c.Format))
	if c.Format != "cef" {
		c.Format = "json"
	}
	c.MinLevel = strings.ToLower(strings.TrimSpace(c.MinLevel))
	switch c.MinLevel {
	case "", "info", "warning", "critical":
	default:
		c.MinLevel = "info"
	}
	cs.cfg.AuditExport = c
	cs.mu.Unlock()
	return cs.save()
}

func auditLevelRank(level string) int {
	switch strings.ToLower(level) {
	case "critical":
		return 3
	case "warning":
		return 2
	default:
		return 1
	}
}

func auditExportAllows(cfg AuditExportConfig, e LogEntry) bool {
	if cfg.MinLevel != "" && auditLevelRank(e.Level) < auditLevelRank(cfg.MinLevel) {
		return false
	}
	if len(cfg.Kinds) == 0 {
		return true
	}
	for _, k := range cfg.Kinds {
		if strings.EqualFold(strings.TrimSpace(k), e.Kind) {
			return true
		}
	}
	return false
}

// ---- bounded, ordered export pipeline ----
//
// exportAuditEntry runs for every AddLog (each proxied HTTP request, forward
// connection, terminal command…). It used to spawn one goroutine per entry per
// sink, each dialing a fresh syslog TCP connection (2s timeout, then UDP) or
// POSTing with 3×5s retries — a slow or unreachable SIEM piled up thousands of
// goroutines and received events out of order. Now entries go through bounded
// queues drained by one worker per sink (order preserved, concurrency capped);
// when a sink falls behind the oldest queued entries are dropped and counted.

// auditExportQueueCap bounds each queue.
const auditExportQueueCap = 4096

type auditExportJob struct {
	cs  *ConfigStore      // evaluated by the dispatcher (no locks on the AddLog path)
	cfg AuditExportConfig // filled in by the dispatcher for the sink workers
	e   LogEntry
}

type auditQueue struct {
	name    string
	ch      chan auditExportJob
	once    sync.Once
	dropped atomic.Int64
	handle  func(auditExportJob)
}

// push enqueues without ever blocking: when full, the oldest entry is dropped.
func (q *auditQueue) push(j auditExportJob) {
	q.once.Do(func() { go q.run() })
	for i := 0; i < 4; i++ {
		select {
		case q.ch <- j:
			return
		default:
		}
		select {
		case <-q.ch:
			if n := q.dropped.Add(1); n == 1 || n%1000 == 0 {
				slog.Warn("审计外发队列已满，丢弃最旧条目", "sink", q.name, "dropped_total", n)
			}
		default:
		}
	}
	q.dropped.Add(1) // lost the race repeatedly to other producers: drop this one
}

func (q *auditQueue) run() {
	for j := range q.ch {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Warn("审计外发处理异常", "sink", q.name, "panic", r)
				}
			}()
			q.handle(j)
		}()
	}
}

var (
	auditDispatchQ = &auditQueue{name: "dispatch", ch: make(chan auditExportJob, auditExportQueueCap)}
	auditWebhookQ  = &auditQueue{name: "webhook", ch: make(chan auditExportJob, auditExportQueueCap)}
	auditSyslogQ   = &auditQueue{name: "syslog", ch: make(chan auditExportJob, auditExportQueueCap)}
)

func init() {
	auditDispatchQ.handle = dispatchAuditJob
	auditWebhookQ.handle = func(j auditExportJob) { pushAuditWebhook(j.cfg.WebhookURL, j.e) }
	sw := &syslogWriter{} // owned by the single syslog worker goroutine
	auditSyslogQ.handle = func(j auditExportJob) { sw.write(j.cfg.SyslogAddr, auditSyslogLine(j.cfg.Format, j.e)) }
}

// dispatchAuditJob applies the export config and fans the entry out to the sinks.
func dispatchAuditJob(j auditExportJob) {
	if j.cs == nil {
		return
	}
	cfg := j.cs.AuditExport()
	if !cfg.Enabled || !auditExportAllows(cfg, j.e) {
		return
	}
	j.cfg = cfg
	if cfg.WebhookURL != "" {
		auditWebhookQ.push(j)
	}
	if cfg.SyslogAddr != "" {
		auditSyslogQ.push(j)
	}
}

// exportAuditEntry hands one audit entry to the export pipeline. It never
// blocks and takes no locks, so the store may call it while holding its mutex.
func (s *Server) exportAuditEntry(e LogEntry) {
	if s == nil || s.cfg == nil {
		return
	}
	auditDispatchQ.push(auditExportJob{cs: s.cfg, e: e})
}

func pushAuditWebhook(urlStr string, e LogEntry) {
	body, err := json.Marshal(map[string]any{
		"timestamp":  e.Timestamp,
		"kind":       e.Kind,
		"level":      e.Level,
		"actor":      e.Actor,
		"ip":         e.IP,
		"host":       e.Host,
		"host_id":    e.Host, // host field often carries hostname or id; SIEM joins on either
		"message":    e.Message,
		"source":     "aiops-monitor",
		"request_id": "", // filled when caller stamps via message prefix; reserved
	})
	if err != nil {
		return
	}
	// SSRF: audit webhook URL is operator-configured — block cloud metadata / link-local.
	ctxClient := newGuardedHTTPClient(5 * time.Second)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := ctxClient.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
			continue
		}
		return
	}
	if lastErr != nil {
		slog.Warn("审计 Webhook 外发失败", "err", lastErr)
	}
}

// auditSyslogLine formats one entry for syslog (CEF or JSON), without newline.
func auditSyslogLine(format string, e LogEntry) string {
	if format == "cef" {
		return fmt.Sprintf("CEF:0|Sreyun|AIOps|1.0|audit|%s|%s|act=%s src=%s dst=%s msg=%s",
			escapeCEF(e.Kind), cefSeverity(e.Level), escapeCEF(e.Actor), escapeCEF(e.IP), escapeCEF(e.Host), escapeCEF(e.Message))
	}
	raw, _ := json.Marshal(e)
	return string(raw)
}

// syslog connection reuse: an idle connection is closed after syslogIdleClose
// (so a peer that dropped it is not written into blindly much later), and any
// connection is recycled after syslogMaxConnAge so a UDP fallback retries TCP.
const (
	syslogIdleClose  = 30 * time.Second
	syslogMaxConnAge = 5 * time.Minute
	syslogIOTimeout  = 2 * time.Second
)

// syslogWriter keeps one connection to the syslog collector, reconnecting on
// error. It is used by a single worker goroutine, so it needs no locking.
type syslogWriter struct {
	addr     string
	conn     net.Conn
	openedAt time.Time
	lastUsed time.Time
	dial     func(network, addr string, timeout time.Duration) (net.Conn, error) // tests
}

func (sw *syslogWriter) close() {
	if sw.conn != nil {
		_ = sw.conn.Close()
		sw.conn = nil
	}
}

func (sw *syslogWriter) connect(addr string) error {
	dial := sw.dial
	if dial == nil {
		dial = net.DialTimeout
	}
	// Prefer TCP for reliability; fall back to UDP if TCP dial fails.
	conn, err := dial("tcp", addr, syslogIOTimeout)
	if err != nil {
		if conn, err = dial("udp", addr, syslogIOTimeout); err != nil {
			return err
		}
	}
	sw.conn, sw.addr, sw.openedAt = conn, addr, time.Now()
	return nil
}

func (sw *syslogWriter) write(addr, line string) {
	if addr == "" {
		return
	}
	if sw.conn != nil && (sw.addr != addr || time.Since(sw.lastUsed) > syslogIdleClose || time.Since(sw.openedAt) > syslogMaxConnAge) {
		sw.close()
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ { // one reconnect on a broken connection
		if sw.conn == nil {
			if err := sw.connect(addr); err != nil {
				slog.Warn("审计 Syslog 连接失败", "addr", addr, "err", err)
				return
			}
		}
		_ = sw.conn.SetWriteDeadline(time.Now().Add(syslogIOTimeout))
		_, err := io.WriteString(sw.conn, line+"\n")
		if err == nil {
			sw.lastUsed = time.Now()
			return
		}
		lastErr = err
		sw.close()
	}
	slog.Warn("审计 Syslog 发送失败", "addr", addr, "err", lastErr)
}

func cefSeverity(level string) string {
	switch strings.ToLower(level) {
	case "critical":
		return "8"
	case "warning":
		return "5"
	default:
		return "3"
	}
}

func escapeCEF(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `|`, `\|`)
	s = strings.ReplaceAll(s, `=`, `\=`)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}

func validateAuditExportConfig(c AuditExportConfig) error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.WebhookURL) == "" && strings.TrimSpace(c.SyslogAddr) == "" {
		return fmt.Errorf("启用审计外发时必须配置 webhook_url 或 syslog_addr")
	}
	if u := strings.TrimSpace(c.WebhookURL); u != "" {
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("webhook_url 无效")
		}
	}
	if a := strings.TrimSpace(c.SyslogAddr); a != "" {
		if _, _, err := net.SplitHostPort(a); err != nil {
			return fmt.Errorf("syslog_addr 须为 host:port")
		}
	}
	return nil
}

func (s *Server) handleGetAuditExport(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.AuditExport())
}

func (s *Server) handleSetAuditExport(w http.ResponseWriter, r *http.Request) {
	var c AuditExportConfig
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_json", Tr(r, "common.invalid_json"))
		return
	}
	if err := validateAuditExportConfig(c); err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	if err := s.cfg.SetAuditExport(c); err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: "更新审计外发配置"})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
