//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

// copyFileOwner gives f the uid/gid recorded in fi. Used when a file is replaced
// through a temp file + rename: the replacement is created by whoever runs the
// agent, and without this a root-run agent would silently take ownership of a
// config the installer had handed to a dedicated service user.
// Best effort: a non-root process cannot chown to another user, and in that case
// it already owns the original file anyway.
func copyFileOwner(f *os.File, fi os.FileInfo) {
	if f == nil || fi == nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = f.Chown(int(st.Uid), int(st.Gid))
}

// fileOwnedByCurrentUser reports whether fi belongs to the effective user of
// this process. Directories under shared locations (/tmp) must pass this before
// anything inside them is trusted.
func fileOwnedByCurrentUser(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Geteuid()
}

// pathTrustedForExec reports whether p (and every directory above it) is owned
// by root and not writable by group or others, i.e. only root could have put
// the file there. Used before running a binary found through another,
// possibly unprivileged, process.
func pathTrustedForExec(p string) bool {
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return false
	}
	for {
		fi, err := os.Stat(p)
		if err != nil {
			return false
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 {
			return false
		}
		// Sticky world-writable dirs (/tmp) still let anyone plant files.
		if fi.Mode().Perm()&0o022 != 0 {
			return false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return true
		}
		p = parent
	}
}
