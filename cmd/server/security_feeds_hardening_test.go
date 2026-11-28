package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 单个超大条目（毒化镜像的 gzip 炸弹）必须在落盘前被拒绝，而不是写完再检查 MaxBytes。
func TestExtractTarGzRejectsOversizedEntryBeforeWriting(t *testing.T) {
	archive := makeTarGz(t, "repo-master", map[string]string{
		"big.md": strings.Repeat("A", 256<<10),
	})
	dst := t.TempDir()
	src := FeedSource{Include: []string{".md"}, MaxFiles: 10, MaxBytes: 64 << 10}
	if _, err := extractTarGz(bytes.NewReader(archive), dst, src); err == nil {
		t.Fatal("超过 MaxBytes 的条目应被拒绝")
	}
	if fi, err := os.Stat(filepath.Join(dst, "big.md")); err == nil {
		t.Fatalf("超限条目不应落盘，实际写入 %d 字节", fi.Size())
	}
}

func TestExtractTarGzWithinBudgetStillWorks(t *testing.T) {
	archive := makeTarGz(t, "repo-master", map[string]string{
		"a.md": strings.Repeat("A", 1000),
		"b.md": strings.Repeat("B", 1000),
	})
	dst := t.TempDir()
	src := FeedSource{Include: []string{".md"}, MaxFiles: 10, MaxBytes: 2000}
	st, err := extractTarGz(bytes.NewReader(archive), dst, src)
	if err != nil {
		t.Fatalf("恰好等于预算的内容不应失败: %v", err)
	}
	if st.Files != 2 || st.Bytes != 2000 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestExtractZipRejectsOversizedEntryBeforeWriting(t *testing.T) {
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, err := zw.Create("repo-master/big.md")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(strings.Repeat("A", 256<<10)))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zpath := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(zpath, zbuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	src := FeedSource{Include: []string{".md"}, MaxFiles: 10, MaxBytes: 64 << 10}
	if _, err := extractZip(zpath, dst, src); err == nil {
		t.Fatal("超过 MaxBytes 的 zip 条目应被拒绝")
	}
	if _, err := os.Stat(filepath.Join(dst, "big.md")); err == nil {
		t.Fatal("超限 zip 条目不应落盘")
	}
}

func TestFeedWriteEntryLimitRemovesPartialFile(t *testing.T) {
	dst := t.TempDir()
	n, err := feedWriteEntry(dst, "x.md", strings.NewReader(strings.Repeat("A", 100)), 0, 10)
	if err != errFeedEntryTooLarge {
		t.Fatalf("err = %v, want errFeedEntryTooLarge", err)
	}
	if n > 11 {
		t.Fatalf("读取超过 limit+1：%d", n)
	}
	if _, err := os.Stat(filepath.Join(dst, "x.md")); err == nil {
		t.Fatal("部分写入的文件应被删除")
	}
}

// 更新任务中途 panic 后，任务必须被标记为结束，否则之后所有更新都会被"已有任务在运行"挡住。
func TestRunUpdatePanicDoesNotLeaveJobRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	m := newFeedManager(t.TempDir())
	m.states = nil // 写入 nil map 会 panic，模拟更新过程中的意外 panic
	cfg := SecurityFeedConfig{MirrorPrefix: srv.URL + "/", TimeoutSec: 60}.withDefaults()
	src := FeedSource{ID: "vulhub", Name: "vulhub", Ref: "master", Include: []string{".md"}}
	if _, err := m.runUpdate(cfg, []FeedSource{src}, "tester"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for m.jobRunning() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if m.jobRunning() {
		t.Fatal("panic 后任务仍处于运行状态")
	}
	job := m.currentJob()
	if job == nil || job.Error == "" {
		t.Fatalf("panic 应记录到任务错误上: %+v", job)
	}
	m.mu.Lock()
	m.states = map[string]FeedState{}
	m.mu.Unlock()
	if _, err := m.runUpdate(cfg, []FeedSource{src}, "tester"); err != nil {
		t.Fatalf("panic 之后应允许再次启动更新: %v", err)
	}
	stopFeedJob(t, m)
}

func TestRedactProxyURL(t *testing.T) {
	cases := map[string]string{
		"":                                  "",
		"http://10.0.0.1:8080":              "http://10.0.0.1:8080",
		"http://user:s3cret@proxy:3128":     "http://user:****@proxy:3128",
		"socks5://tok3n@proxy:1080":         "socks5://****@proxy:1080",
		"https://u:p%40ss@proxy.example/x/": "https://u:****@proxy.example/x/",
	}
	for in, want := range cases {
		if got := redactProxyURL(in); got != want {
			t.Errorf("redactProxyURL(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(redactProxyURL(in), "s3cret") || strings.Contains(redactProxyURL(in), "tok3n") {
			t.Errorf("凭据泄漏: %q", redactProxyURL(in))
		}
	}
}

func TestRestoreMaskedProxyURL(t *testing.T) {
	stored := "http://user:s3cret@proxy:3128"
	if got := restoreMaskedProxyURL("http://user:****@proxy:3128", stored); got != stored {
		t.Errorf("原样回传应还原: %q", got)
	}
	if got := restoreMaskedProxyURL("http://user:****@newproxy:8080", stored); got != "http://user:s3cret@newproxy:8080" {
		t.Errorf("修改主机时应保留密码: %q", got)
	}
	if got := restoreMaskedProxyURL("http://other:newpw@proxy:3128", stored); got != "http://other:newpw@proxy:3128" {
		t.Errorf("显式新密码不应被覆盖: %q", got)
	}
	if got := restoreMaskedProxyURL("socks5://****@proxy:1080", "socks5://tok3n@proxy:1080"); got != "socks5://tok3n@proxy:1080" {
		t.Errorf("仅用户名凭据应还原: %q", got)
	}
}

// 情报源状态（operator 可读）与 /config（viewer 可读）都不得返回代理密码；
// 回传脱敏值保存时不得把真实密码覆盖成 ****。
func TestFeedProxyCredentialsNotExposed(t *testing.T) {
	s := newFeedTestServer(t)
	if err := s.cfg.SetSecurityFeeds(SecurityFeedConfig{ProxyURL: "http://user:s3cret@10.0.0.1:3128"}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleSecurityFeedStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/security/feeds", nil))
	if strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatalf("feeds 状态泄漏代理密码: %s", rec.Body.String())
	}
	got := decodeFeedStatus(t, rec.Body.Bytes())
	if got.Config.ProxyURL != "http://user:****@10.0.0.1:3128" {
		t.Fatalf("脱敏格式不符: %q", got.Config.ProxyURL)
	}

	cfgJSON, _ := json.Marshal(s.sanitizedConfig())
	if strings.Contains(string(cfgJSON), "s3cret") {
		t.Fatal("GET /config 泄漏情报源代理密码")
	}

	// 浏览器原样回传脱敏值
	req := httptest.NewRequest(http.MethodPost, "/api/v1/security/feeds/config",
		strings.NewReader(`{"proxy_url":"http://user:****@10.0.0.1:3128"}`))
	rec = httptest.NewRecorder()
	s.handleSetSecurityFeedConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save -> %d %s", rec.Code, rec.Body.String())
	}
	if p := s.cfg.SecurityFeeds().ProxyURL; p != "http://user:s3cret@10.0.0.1:3128" {
		t.Fatalf("脱敏值覆盖了真实代理密码: %q", p)
	}
	if strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatal("保存响应泄漏代理密码")
	}
}

func TestFeedNetErrorRedactsProxy(t *testing.T) {
	cfg := SecurityFeedConfig{ProxyURL: "http://user:s3cret@10.0.0.1:3128"}
	msg := feedNetError(cfg, &testNetErr{"proxyconnect tcp: connection refused"})
	if strings.Contains(msg, "s3cret") {
		t.Fatalf("任务日志泄漏代理密码: %q", msg)
	}
}

type testNetErr struct{ s string }

func (e *testNetErr) Error() string { return e.s }

func TestEnvProxyHintRedactsCredentials(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTPS_PROXY", "http://corp:envs3cret@proxy:3128")
	if got := envProxyHint(); strings.Contains(got, "envs3cret") || !strings.HasPrefix(got, "HTTPS_PROXY=") {
		t.Fatalf("envProxyHint = %q", got)
	}
}

// 通用设置保存（POST /config）不得改动由独立端点管理的情报源配置。
func TestConfigSetPreservesSecurityFeeds(t *testing.T) {
	s := newFeedTestServer(t)
	if err := s.cfg.SetSecurityFeeds(SecurityFeedConfig{ProxyURL: "http://user:s3cret@10.0.0.1:3128", Sources: []string{"vulhub"}}); err != nil {
		t.Fatal(err)
	}
	in := s.sanitizedConfig() // 浏览器拿到的是脱敏版，再整体回传
	if err := s.cfg.Set(in); err != nil {
		t.Fatal(err)
	}
	got := s.cfg.SecurityFeeds()
	if got.ProxyURL != "http://user:s3cret@10.0.0.1:3128" || len(got.Sources) != 1 || got.Sources[0] != "vulhub" {
		t.Fatalf("通用设置保存覆盖了情报源配置: %+v", got)
	}
}
