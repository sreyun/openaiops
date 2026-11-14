package main

import (
	"sort"
	"time"
)

// pruneExpiredUnixMap deletes entries whose unix expiry is before now.
// If still over max after prune, evicts the entries that expire soonest (the
// oldest ones, since callers use a fixed TTL) instead of arbitrary keys: random
// eviction let a burst of anonymous OAuth logins delete a legitimate user's
// in-flight state, so their callback failed with "state".
func pruneExpiredUnixMap[V any](m map[string]V, now int64, max int, expiry func(V) int64) {
	if m == nil {
		return
	}
	for k, v := range m {
		if expiry(v) > 0 && expiry(v) < now {
			delete(m, k)
		}
	}
	if max <= 0 || len(m) <= max {
		return
	}
	type kv struct {
		k   string
		exp int64
	}
	all := make([]kv, 0, len(m))
	for k, v := range m {
		all = append(all, kv{k, expiry(v)})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].exp < all[j].exp })
	for _, e := range all[:len(m)-max] {
		delete(m, e.k)
	}
}

// capUnixMapPerClient keeps fewer than perClient live entries owned by client
// (evicting that client's oldest first) so one source cannot fill a shared
// ephemeral-state map and push everyone else's entries out. Call it right
// before inserting a new entry for client.
func capUnixMapPerClient[V any](m map[string]V, client string, perClient int, owner func(V) string, expiry func(V) int64) {
	if m == nil || client == "" || perClient <= 0 {
		return
	}
	type kv struct {
		k   string
		exp int64
	}
	var mine []kv
	for k, v := range m {
		if owner(v) == client {
			mine = append(mine, kv{k, expiry(v)})
		}
	}
	if len(mine) < perClient {
		return
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].exp < mine[j].exp })
	for _, e := range mine[:len(mine)-perClient+1] {
		delete(m, e.k)
	}
}

// pruneExpiredTimeMap mirrors pruneExpiredUnixMap for time.Time expiries.
func pruneExpiredTimeMap[V any](m map[string]V, now time.Time, max int, expiry func(V) time.Time) {
	if m == nil {
		return
	}
	for k, v := range m {
		exp := expiry(v)
		if !exp.IsZero() && now.After(exp) {
			delete(m, k)
		}
	}
	if max <= 0 || len(m) <= max {
		return
	}
	n := len(m) - max
	for k := range m {
		delete(m, k)
		n--
		if n <= 0 {
			break
		}
	}
}

// capStringMap drops surplus keys when len exceeds max (no expiry semantics).
func capStringMap[V any](m map[string]V, max int) {
	if m == nil || max <= 0 || len(m) <= max {
		return
	}
	n := len(m) - max
	for k := range m {
		delete(m, k)
		n--
		if n <= 0 {
			break
		}
	}
}

const (
	maxOIDCStates   = 4096
	maxSSOStates    = 4096
	maxOAuthPerIP   = 32 // outstanding OIDC/SSO login states per client IP
	maxSMSCodes     = 2048
	maxSMSLast      = 2048
	maxTermAttempts = 4096
	maxTOTPUsed     = 8192
)
