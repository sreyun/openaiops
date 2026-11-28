package main

import (
	"bytes"
	"strings"
)

// swVersionPlaceholder is the version marker reserved in web/sw.js.
const swVersionPlaceholder = "__AIOPS_VERSION__"

// stampServiceWorker replaces the version placeholder in the Service Worker
// source with the current appVersion.
//
// It has to happen server-side: browsers decide whether a Service Worker was
// updated by comparing the bytes of sw.js. With a constant cache name the file
// never changes across releases, so the browser never installs the new worker,
// its activate step never runs, and the previous release's cached shell keeps
// being served after an upgrade. One release = one new sw.js = one normal
// update and old-cache cleanup.
//
// Development builds without an injected version keep a constant stamp, which
// is what we want: rebuilding locally should not reinstall the worker each time.
func stampServiceWorker(src []byte) []byte {
	return bytes.ReplaceAll(src, []byte(swVersionPlaceholder), []byte(swCacheVersion()))
}

// swCacheVersion normalizes appVersion to characters that are safe inside a
// cache name.
func swCacheVersion() string {
	v := strings.TrimSpace(appVersion)
	if v == "" {
		v = "dev"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, v)
}
