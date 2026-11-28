//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
)

// copyFileOwner is a no-op on Windows: a file created inside a directory
// inherits that directory's ACL, which is what protects the install dir.
func copyFileOwner(*os.File, os.FileInfo) {}

// fileOwnedByCurrentUser always reports true on Windows. Access there is decided
// by ACLs rather than a uid, and the callers only use private locations (the
// install dir, the profile cache dir) on this platform.
func fileOwnedByCurrentUser(fi os.FileInfo) bool { return fi != nil }

// pathTrustedForExec reports whether p lies under a directory that only
// administrators can write by default (Program Files, the Windows directory).
// Used before running a binary found through another, possibly unprivileged,
// process: a JDK unpacked into a user-writable folder must not be executed by
// the SYSTEM agent.
func pathTrustedForExec(p string) bool {
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return false
	}
	lp := strings.ToLower(p)
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "SystemRoot"} {
		root := strings.TrimSpace(os.Getenv(env))
		if root == "" {
			continue
		}
		root = strings.ToLower(filepath.Clean(root)) + string(filepath.Separator)
		if strings.HasPrefix(lp, root) {
			return true
		}
	}
	return false
}
