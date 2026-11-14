package main

import (
	"bufio"
	"encoding/json"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// 审计外发曾对每条日志各起 goroutine、各拨一次新的 syslog TCP 连接：SIEM 一慢就堆出
// 成千上万个 goroutine，且到达顺序错乱。现在是有界队列 + 每个出口一个 worker：
// 顺序保持，连接复用。
func TestAuditExportSyslogOrderedAndReusesConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	lines := make(chan string, 256)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					lines <- sc.Text()
				}
			}(c)
		}
	}()

	cfg := newTestConfigStore(t)
	if err := cfg.SetAuditExport(AuditExportConfig{Enabled: true, SyslogAddr: ln.Addr().String(), Format: "json"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg}
	const n = 60
	for i := 0; i < n; i++ {
		s.exportAuditEntry(LogEntry{Kind: KindOperation, Level: "info", Message: "audit-" + strconv.Itoa(i)})
	}
	for i := 0; i < n; i++ {
		select {
		case l := <-lines:
			var e LogEntry
			if err := json.Unmarshal([]byte(l), &e); err != nil {
				t.Fatalf("bad syslog line %q: %v", l, err)
			}
			if want := "audit-" + strconv.Itoa(i); e.Message != want {
				t.Fatalf("out of order: got %q want %q", e.Message, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d/%d entries exported", i, n)
		}
	}
	if got := accepted.Load(); got != 1 {
		t.Fatalf("syslog connection must be reused, %d connections opened", got)
	}
}

// 出口卡住时，入队绝不阻塞调用方（AddLog 在持有 store 锁时调用），队列有上限、丢最旧并计数。
func TestAuditQueueIsBoundedAndNonBlocking(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	q := &auditQueue{name: "test", ch: make(chan auditExportJob, 8), handle: func(auditExportJob) { <-block }}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			q.push(auditExportJob{e: LogEntry{Message: strconv.Itoa(i)}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("push blocked on a stuck sink")
	}
	if len(q.ch) > cap(q.ch) {
		t.Fatalf("queue overflowed: %d", len(q.ch))
	}
	if q.dropped.Load() == 0 {
		t.Fatal("overflow must be counted as dropped")
	}
	// 留在队列里的是最新的条目。
	var last string
	for len(q.ch) > 0 {
		last = (<-q.ch).e.Message
	}
	if last != "999" {
		t.Fatalf("newest entry should survive overflow, last queued = %q", last)
	}
}

// 断掉的 syslog 连接会重连一次后补发，不丢这条。
func TestSyslogWriterReconnectsOnBrokenConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	lines := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					lines <- sc.Text()
				}
			}(c)
		}
	}()
	sw := &syslogWriter{}
	sw.write(ln.Addr().String(), "first")
	if sw.conn == nil {
		t.Fatal("expected an open connection")
	}
	_ = sw.conn.Close() // 模拟连接被对端/网络断开
	sw.write(ln.Addr().String(), "second")
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case l := <-lines:
			got[l] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("missing lines, got %v", got)
		}
	}
	if !got["first"] || !got["second"] {
		t.Fatalf("lines lost: %v", got)
	}
}
