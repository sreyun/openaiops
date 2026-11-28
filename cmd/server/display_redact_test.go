package main

import (
	"strings"
	"testing"
)

func TestHostDisplayLabelNeverShowsID(t *testing.T) {
	got := hostDisplayLabel("", "", "ABCDEF0123456789")
	if got != "未知主机" {
		t.Fatalf("want placeholder, got %q", got)
	}
	got = hostDisplayLabel("web-1", "10.0.0.1", "ABCDEF0123456789")
	if got != "web-1 (10.0.0.1)" {
		t.Fatalf("got %q", got)
	}
}

func TestRedactUserFacingText(t *testing.T) {
	in := "请在 hermes 上检查主机 ABCDEF0123456789 的 CPU"
	out := redactUserFacingText(in, map[string]string{"ABCDEF0123456789": "web-1 (10.0.0.1)"})
	if strings.Contains(strings.ToLower(out), "hermes") {
		t.Fatalf("hermes leaked: %q", out)
	}
	if strings.Contains(out, "ABCDEF0123456789") {
		t.Fatalf("host id leaked: %q", out)
	}
	if !strings.Contains(out, "web-1 (10.0.0.1)") {
		t.Fatalf("label missing: %q", out)
	}
	if !strings.Contains(out, "智能运维服务") {
		t.Fatalf("brand rewrite missing: %q", out)
	}

	// Historical shortID (8 hex) in delete messages
	short := redactUserFacingText("删除主机 ABCDEF01", map[string]string{"ABCDEF0123456789": "web-1 (10.0.0.1)"})
	if strings.Contains(short, "ABCDEF01") {
		t.Fatalf("short id leaked: %q", short)
	}
	if !strings.Contains(short, "web-1 (10.0.0.1)") {
		t.Fatalf("short id label missing: %q", short)
	}

	// A full-length ID of a host that no longer exists is still scrubbed …
	orphan := redactUserFacingText("关闭远程终端 0123456789abcdef0123456789abcdef", nil)
	if strings.Contains(orphan, "0123456789abcdef0123456789abcdef") || !strings.Contains(orphan, "未知主机") {
		t.Fatalf("orphan host id leaked: %q", orphan)
	}
}

// Ordinary numbers and short hashes are not host IDs: the last-resort scrub used to
// turn every 8–32 char hex/decimal run into 「未知主机」, corrupting AI answers and
// audit lines (PIDs, byte counts, timestamps, container IDs, pod hashes).
func TestRedactUserFacingTextKeepsNumbersAndShortHashes(t *testing.T) {
	labels := map[string]string{"abcdef0123456789abcdef0123456789": "web-1 (10.0.0.1)"}
	cases := []string{
		"AI: 进程 PID 12345678 占用 104857600 字节",
		"时间戳 1731571200 的样本",
		"pod web-7d9f8c6b5d-x2x9z 重启",
		"容器 3f4e5d6c7b8a 已停止",
		"提交 deadbeefcafe 已部署",
	}
	for _, in := range cases {
		if got := redactUserFacingText(in, labels); got != in {
			t.Errorf("redact(%q) = %q, want unchanged", in, got)
		}
		rd := (&Server{}).newActivityRedactor(labels)
		if got := rd.sanitize(LogEntry{Message: in}).Message; got != in {
			t.Errorf("activity sanitize(%q) = %q, want unchanged", in, got)
		}
	}
	// Known IDs, their short form and longer truncations still map to the label.
	for _, in := range []string{
		"主机 abcdef0123456789abcdef0123456789 CPU 高",
		"删除主机 abcdef01",
		"主机 abcdef0123456 离线",
	} {
		got := redactUserFacingText(in, labels)
		if strings.Contains(got, "abcdef01") || !strings.Contains(got, "web-1 (10.0.0.1)") {
			t.Errorf("redact(%q) = %q, want host label", in, got)
		}
	}
}
