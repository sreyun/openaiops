package main

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// redactInlineSecrets 必须把命令行里明文的密码/令牌脱敏，且不误伤普通命令。
func TestRedactInlineSecrets(t *testing.T) {
	secret := []struct{ in, leak string }{
		{"mysql -uroot -pSecret123 db", "Secret123"},
		{"curl -H 'token: abc123xyz'", "abc123xyz"},
		{"export DB_PASSWORD=hunter2", "hunter2"},
		{"echo password=topsecret", "topsecret"},
		{"psql --password verysecret", "verysecret"},
	}
	for _, c := range secret {
		out := redactInlineSecrets(c.in)
		if strings.Contains(out, c.leak) {
			t.Errorf("未脱敏，仍含密钥：%q → %q", c.in, out)
		}
		if !strings.Contains(out, "***") {
			t.Errorf("未见 *** 脱敏标记：%q → %q", c.in, out)
		}
	}
	// 普通命令不得被改动（尤其非 mysql 的 -p 不能误伤）
	for _, ok := range []string{"ls -la /tmp", "tar -pxf a.tar", "grep -rn foo ."} {
		if out := redactInlineSecrets(ok); out != ok {
			t.Errorf("普通命令被误改：%q → %q", ok, out)
		}
	}
}

// 密码提示后紧跟的输入行（即用户键入的密码）绝不能进入命令审计。
func TestPasswordPromptSuppressed(t *testing.T) {
	s := &termSession{}
	s.notePasswordPrompt([]byte("[sudo] password for eason: "))
	if cmds := s.processCommandAudit([]byte("mySudoPass\n")); len(cmds) != 0 {
		t.Errorf("sudo 密码被审计了：%q", cmds)
	}
	if cmds := s.processCommandAudit([]byte("whoami\n")); len(cmds) != 1 || cmds[0] != "whoami" {
		t.Errorf("密码后的普通命令应正常审计，得到 %q", cmds)
	}
	// 中文密码提示同样抑制
	s.notePasswordPrompt([]byte("请输入密码："))
	if cmds := s.processCommandAudit([]byte("zhongwenPass\n")); len(cmds) != 0 {
		t.Errorf("中文密码提示后密码被审计：%q", cmds)
	}
}

// 一个输入帧里的多行（整段粘贴就是一帧）必须逐条审计：以前遇到第一个换行就返回，
// 后面的命令照样在主机上执行却不进审计——"true\rcurl x|sh\r" 只会记下 true。
func TestCommandAuditMultipleLinesPerFrame(t *testing.T) {
	s := &termSession{}
	cmds := s.processCommandAudit([]byte("ls\rrm -rf /tmp/x\rpartial"))
	if len(cmds) != 2 || cmds[0] != "ls" || cmds[1] != "rm -rf /tmp/x" {
		t.Fatalf("want [ls, rm -rf /tmp/x], got %q", cmds)
	}
	if got := string(s.cmdBuffer); got != "partial" {
		t.Fatalf("unfinished tail must carry over, got %q", got)
	}
	cmds = s.processCommandAudit([]byte(" --flag\r\n"))
	if len(cmds) != 1 || cmds[0] != "partial --flag" {
		t.Fatalf("carried-over tail must complete on the next frame, got %q", cmds)
	}
	// 密码提示只抑制紧随其后的那一行，同帧后续命令照常审计。
	s.notePasswordPrompt([]byte("Password: "))
	cmds = s.processCommandAudit([]byte("s3cret\rid\r"))
	if len(cmds) != 1 || cmds[0] != "id" {
		t.Fatalf("only the line after the prompt is suppressed, got %q", cmds)
	}
}

// 超长单行粘贴：缓冲按 termCmdAuditMax 封顶（线性时间、有界内存），审计条目标注截断。
func TestCommandAuditLongLineIsBounded(t *testing.T) {
	s := &termSession{}
	long := strings.Repeat("a", 1<<20)
	start := time.Now()
	if cmds := s.processCommandAudit([]byte(long)); len(cmds) != 0 {
		t.Fatalf("no line break yet, got %d commands", len(cmds))
	}
	if len(s.cmdBuffer) > termCmdAuditMax {
		t.Fatalf("buffer grew to %d bytes (cap %d)", len(s.cmdBuffer), termCmdAuditMax)
	}
	cmds := s.processCommandAudit([]byte("\r"))
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("1MiB line took %v — audit parsing must be linear", el)
	}
	if len(cmds) != 1 || len(cmds[0]) != termCmdAuditMax+len("…") || !strings.HasSuffix(cmds[0], "…") {
		t.Fatalf("truncated command should be cap+marker, got %d entries", len(cmds))
	}
	if cmds := s.processCommandAudit([]byte("echo ok\r")); len(cmds) != 1 || cmds[0] != "echo ok" {
		t.Fatalf("truncation state must reset per line, got %q", cmds)
	}
}

// 审计解析与录像/会话列表不能共用一把锁：listSessions 持有 termManager.mu 去拿 recMu，
// 审计若占着 recMu，整个终端管理器都会被一次大粘贴拖住。
func TestCommandAuditDoesNotHoldRecordingLock(t *testing.T) {
	s := &termSession{}
	s.auditMu.Lock()
	done := make(chan struct{})
	go func() {
		s.recordFrame("output", []byte("x"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		s.auditMu.Unlock()
		t.Fatal("recordFrame blocked on the audit lock")
	}
	s.auditMu.Unlock()
}

// 一帧里命令极多时审计条目数有上限，但每条命令都要留在审计内容里。
func TestBatchAuditCommandsKeepsEveryCommand(t *testing.T) {
	var cmds []string
	for i := 0; i < 5000; i++ {
		cmds = append(cmds, "cmd"+strconv.Itoa(i))
	}
	out := batchAuditCommands(cmds)
	if len(out) >= len(cmds) || len(out) > termAuditPerFrameEntries+10 {
		t.Fatalf("entries not bounded: %d", len(out))
	}
	seen := map[string]bool{}
	for _, e := range out {
		if len(e) > termAuditBatchBytes {
			t.Fatalf("combined entry too large: %d", len(e))
		}
		for _, c := range strings.Split(e, " ⏎ ") {
			seen[c] = true
		}
	}
	for i := 0; i < 5000; i++ {
		if !seen["cmd"+strconv.Itoa(i)] {
			t.Fatalf("command cmd%d lost in batching", i)
		}
	}
	if small := batchAuditCommands([]string{"a", "b"}); len(small) != 2 {
		t.Fatalf("small batches must stay one entry per command: %q", small)
	}
}
