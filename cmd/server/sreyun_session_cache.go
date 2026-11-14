package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"
	"time"
)

// Rolling history-summary cache for Sreyun chat sessions.
//
// compressHistory summarizes older turns incrementally: it only folds the
// messages that became "old" since the previous turn into the prior summary.
// That state lived on SreyunSession, but resolveSession builds a fresh session
// per HTTP request, so every turn of a long session started from zero and
// re-summarized the whole older history with an extra synchronous LLM call
// before the real request. The summary is now kept per session id across
// requests, guarded by a digest of the summarized prefix so an edited or undone
// history never reuses a stale summary.

const (
	// sessionSummaryCacheMax bounds the number of sessions kept in memory.
	sessionSummaryCacheMax = 256
	// coldSummaryMaxMsgs bounds a cold-start summary (after a restart or cache
	// eviction) to the most recent older messages instead of the whole session.
	coldSummaryMaxMsgs = 80
)

type sessionSummaryEntry struct {
	summary string
	count   int    // number of leading history messages the summary covers
	prefix  string // digest of history[:count]
	at      time.Time
}

type sessionSummaryCache struct {
	mu sync.Mutex
	m  map[int64]sessionSummaryEntry
}

// historyPrefixDigest fingerprints role+content of history[:n].
func historyPrefixDigest(history []map[string]string, n int) string {
	h := sha256.New()
	for _, m := range history[:n] {
		_, _ = io.WriteString(h, m["role"])
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, m["content"])
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// lookup returns the cached summary for a session when it still matches the
// beginning of history; ("", 0) otherwise.
func (c *sessionSummaryCache) lookup(id int64, history []map[string]string) (string, int) {
	if c == nil || id <= 0 {
		return "", 0
	}
	c.mu.Lock()
	e, ok := c.m[id]
	c.mu.Unlock()
	if !ok || e.summary == "" || e.count <= 0 || e.count > len(history) {
		return "", 0
	}
	if historyPrefixDigest(history, e.count) != e.prefix {
		return "", 0
	}
	return e.summary, e.count
}

// store remembers the summary of history[:count] for a session.
func (c *sessionSummaryCache) store(id int64, history []map[string]string, summary string, count int) {
	if c == nil || id <= 0 || summary == "" || count <= 0 || count > len(history) {
		return
	}
	e := sessionSummaryEntry{summary: summary, count: count, prefix: historyPrefixDigest(history, count), at: time.Now()}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[int64]sessionSummaryEntry{}
	}
	c.m[id] = e
	for len(c.m) > sessionSummaryCacheMax {
		var oldest int64
		var oldestAt time.Time
		first := true
		for k, v := range c.m {
			if first || v.at.Before(oldestAt) {
				oldest, oldestAt, first = k, v.at, false
			}
		}
		delete(c.m, oldest)
	}
}

// coldSummaryStart is the priorCount to use when no cached summary exists: it
// skips the oldest messages so a cold start summarizes at most
// coldSummaryMaxMsgs messages instead of the entire session.
func coldSummaryStart(historyLen, keepRecentTurns int) int {
	if keepRecentTurns < 2 {
		keepRecentTurns = 2
	}
	if skip := historyLen - keepRecentTurns*2 - coldSummaryMaxMsgs; skip > 0 {
		return skip
	}
	return 0
}

// compressSessionHistory compresses a session's history for the LLM, reusing
// the cached rolling summary across requests. It returns the messages to send;
// the session's Summary/SummarizedCount are updated and the cache refreshed.
func (h *SreyunCore) compressSessionHistory(cfg AIConfig, session *SreyunSession, keepRecentTurns int) []map[string]string {
	hist := llmHistoryMessages(session.Messages)
	prior, priorCount := session.Summary, session.SummarizedCount
	if prior == "" && priorCount == 0 {
		prior, priorCount = h.summaries.lookup(session.ID, hist)
		// A summary reaching into the recent window (history shrank, e.g. undo)
		// would duplicate messages that are sent verbatim: rebuild instead.
		if priorCount > len(hist)-keepRecentTurns*2 {
			prior, priorCount = "", 0
		}
	}
	if prior == "" && priorCount == 0 {
		priorCount = coldSummaryStart(len(hist), keepRecentTurns)
	}
	compressed, newSummary, newCount := compressHistory(cfg, hist, keepRecentTurns, prior, priorCount)
	session.Summary, session.SummarizedCount = newSummary, newCount
	h.summaries.store(session.ID, hist, newSummary, newCount)
	return compressed
}

// rememberSessionSummary re-keys the session's summary after a new session got
// its id from the first save.
func (h *SreyunCore) rememberSessionSummary(session *SreyunSession) {
	if session == nil || session.Summary == "" || session.SummarizedCount <= 0 {
		return
	}
	h.summaries.store(session.ID, llmHistoryMessages(session.Messages), session.Summary, session.SummarizedCount)
}
