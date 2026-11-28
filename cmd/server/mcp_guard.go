package main

import (
	"sync"
	"time"
)

// mcpAccessGuard protects the MCP server endpoint, which sits outside the
// global API rate limiter (apiRateLimitSkip) and outside cookie auth:
//
//   - failed Bearer attempts are counted per client IP; past the threshold the
//     IP gets 429 for the rest of the window, so admin-chosen MCP tokens cannot
//     be guessed at line speed. The block applies to valid tokens too —
//     answering differently for a valid token would keep the oracle open;
//   - long-lived GET SSE streams are capped per token, so one token holder
//     cannot pin unlimited goroutines/tickers (there is no server WriteTimeout).
type mcpAccessGuard struct {
	mu      sync.Mutex
	fails   map[string][]int64 // client IP → failed-auth unix timestamps
	streams map[string]int     // token key → open GET SSE streams
}

const (
	mcpAuthFailWindowSec = 60
	mcpAuthMaxFailures   = 20 // per IP per window
	mcpAuthMaxFailKeys   = 10000
	mcpMaxSSEPerToken    = 4
)

var mcpGuardInitMu sync.Mutex

// mcpAccess returns the server's guard, creating it on first use (tests and
// helpers build *Server literals without going through NewServer).
func (s *Server) mcpAccess() *mcpAccessGuard {
	mcpGuardInitMu.Lock()
	defer mcpGuardInitMu.Unlock()
	if s.mcpGuard == nil {
		s.mcpGuard = &mcpAccessGuard{fails: map[string][]int64{}, streams: map[string]int{}}
	}
	return s.mcpGuard
}

// authBlocked reports whether ip has exhausted its failed-auth budget.
func (g *mcpAccessGuard) authBlocked(ip string) bool {
	cutoff := time.Now().Unix() - mcpAuthFailWindowSec
	g.mu.Lock()
	defer g.mu.Unlock()
	boundFailureMap(g.fails, cutoff, mcpAuthMaxFailKeys, mcpAuthMaxFailures, ip)
	kept := g.fails[ip][:0]
	for _, t := range g.fails[ip] {
		if t > cutoff {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(g.fails, ip)
		return false
	}
	g.fails[ip] = kept
	return len(kept) >= mcpAuthMaxFailures
}

// authFailed records one failed Bearer attempt from ip.
func (g *mcpAccessGuard) authFailed(ip string) {
	now := time.Now().Unix()
	g.mu.Lock()
	g.fails[ip] = append(g.fails[ip], now)
	g.mu.Unlock()
}

// acquireSSE reserves one GET SSE stream slot for key; false when the token
// already holds mcpMaxSSEPerToken open streams.
func (g *mcpAccessGuard) acquireSSE(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streams[key] >= mcpMaxSSEPerToken {
		return false
	}
	g.streams[key]++
	return true
}

func (g *mcpAccessGuard) releaseSSE(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.streams[key] <= 1 {
		delete(g.streams, key)
		return
	}
	g.streams[key]--
}
