//go:build linux

package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// linuxInteractiveShellInvocation returns how to spawn an interactive shell that
// escapes the agent service's mount namespace (systemd ProtectSystem/PrivateTmp
// remount /etc and /tmp read-only even for User=root). When possible we nsenter
// into PID 1's namespaces so the remote terminal matches a normal root login.
func linuxInteractiveShellInvocation(sh string, shArgs []string, dir string) (name string, args []string, viaNsenter bool) {
	if os.Geteuid() != 0 {
		return sh, shArgs, false
	}
	nsenter, err := exec.LookPath("nsenter")
	if err != nil {
		return sh, shArgs, false
	}
	if _, err := os.Stat("/proc/1/ns/mnt"); err != nil {
		return sh, shArgs, false
	}
	// Skip when we already share PID 1's mount ns (no sandbox active).
	if sameMountNS(os.Getpid(), 1) && etcWritable() {
		return sh, shArgs, false
	}

	// Always enter host mount/uts/ipc/net ns as root — fixes "root but /etc is
	// read-only" under ProtectSystem=strict/full and PrivateTmp.
	// --wd is applied after setns in util-linux nsenter: use a *host* path
	// (never a sandbox-probed PrivateTmp /tmp or install-dir fallback).
	args = []string{"-t", "1", "-m", "-u", "-i", "-n"}
	wd := "/root"
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" && !strings.HasPrefix(home, "/tmp") && home != "/" {
		// Prefer configured HOME when it looks like a real host home (not PrivateTmp).
		if strings.HasPrefix(home, "/root") || strings.HasPrefix(home, "/home/") {
			wd = home
		}
	}
	_ = dir // caller may pass sandbox cwd; ignore for nsenter --wd
	// nsenter starting is not the same as nsenter working: without CAP_SYS_ADMIN
	// (user-ns containers, seccomp, NoNewPrivileges) setns fails at runtime, the
	// shell never appears and the terminal closed at once instead of falling back
	// to a plain shell. Probe once per wd and remember the answer.
	if !nsenterWorks(nsenter, wd) {
		slog.Warn("nsenter 无法进入宿主机命名空间，远程终端使用普通 shell", "wd", wd)
		return sh, shArgs, false
	}
	args = append(args, "--wd="+wd)
	args = append(args, "--", sh)
	args = append(args, shArgs...)
	slog.Info("远程终端经 nsenter 进入宿主机挂载命名空间", "shell", sh, "wd", wd)
	return nsenter, args, true
}

var nsenterProbe sync.Map // wd -> bool

// nsenterWorks runs "nsenter ... -- true" once per wd (3s budget).
func nsenterWorks(nsenter, wd string) bool {
	if v, ok := nsenterProbe.Load(wd); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := exec.CommandContext(ctx, nsenter, "-t", "1", "-m", "-u", "-i", "-n", "--wd="+wd, "--", "true").Run()
	ok := err == nil
	nsenterProbe.Store(wd, ok)
	return ok
}

// linuxInteractiveShellInvocationPlain is the non-nsenter fallback when nsenter
// fails to start (BusyBox without --wd, missing host path, etc.).
func linuxInteractiveShellInvocationPlain(sh string, shArgs []string) (string, []string, bool) {
	return sh, shArgs, false
}

func sameMountNS(pidA, pidB int) bool {
	a, err1 := os.Readlink(filepath.Join("/proc", strconv.Itoa(pidA), "ns", "mnt"))
	b, err2 := os.Readlink(filepath.Join("/proc", strconv.Itoa(pidB), "ns", "mnt"))
	return err1 == nil && err2 == nil && a == b
}

// pathWritable reports whether the current process can create/write under path.
// Used to detect systemd ProtectSystem remounting /etc read-only.
func pathWritable(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if fi.IsDir() {
		f, err := os.CreateTemp(path, ".aiops-wtest-*")
		if err != nil {
			return false
		}
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return true
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func etcWritable() bool {
	return pathWritable("/etc")
}

func termPrivilegeDiag() string {
	var b strings.Builder
	b.WriteString("uid=")
	b.WriteString(strconv.Itoa(os.Geteuid()))
	b.WriteString(" euid_ok=")
	if os.Geteuid() == 0 {
		b.WriteString("yes")
	} else {
		b.WriteString("no")
	}
	b.WriteString(" /etc_writable=")
	if etcWritable() {
		b.WriteString("yes")
	} else {
		b.WriteString("no")
	}
	b.WriteString(" same_mnt_as_pid1=")
	if sameMountNS(os.Getpid(), 1) {
		b.WriteString("yes")
	} else {
		b.WriteString("no")
	}
	if home := userHomeDir(); home != "" {
		b.WriteString(" home_writable=")
		if pathWritable(home) {
			b.WriteString("yes")
		} else {
			b.WriteString("no")
		}
	}
	if target, err := os.Readlink("/etc/resolv.conf"); err == nil {
		b.WriteString(" resolv.conf->")
		b.WriteString(filepath.Clean(target))
	}
	return b.String()
}
