//go:build windows

package main

import "os"

// copyFileOwner is a no-op on Windows: a file created inside a directory
// inherits that directory's ACL, which is what protects the install dir.
func copyFileOwner(*os.File, os.FileInfo) {}

// fileOwnedByCurrentUser always reports true on Windows. Access there is decided
// by ACLs rather than a uid, and the callers only use private locations (the
// install dir, the profile cache dir) on this platform.
func fileOwnedByCurrentUser(fi os.FileInfo) bool { return fi != nil }
