//go:build !windows

package main

import (
	"os"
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
