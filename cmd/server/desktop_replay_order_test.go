package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"aiops-monitor/shared"
)

// 远程桌面下载文件时，Agent 以 'D' 分片连续推送，中间夹着画面帧。整理画面积压
// 时原先把捞出来的控制帧"放回队尾"，分片顺序被打乱——浏览器按到达顺序拼接，
// 大小对得上却内容错乱。控制帧之间（以及相对其后的帧）必须保持原序。
func TestDeskTrimVideoBacklogKeepsControlFrameOrder(t *testing.T) {
	s := &deskSession{toBrowser: make(chan []byte, 32), done: make(chan struct{})}
	for i := 1; i <= 10; i++ {
		if !s.enqueueBrowser([]byte("D" + strconv.Itoa(i))) {
			t.Fatal("enqueue D failed")
		}
	}
	if !s.enqueueBrowser([]byte("Kframe")) {
		t.Fatal("enqueue K failed")
	}
	if !s.enqueueBrowser([]byte("E")) {
		t.Fatal("enqueue E failed")
	}
	var got []string
	for _, f := range drainToBrowser(s) {
		got = append(got, string(f))
	}
	want := []string{"D1", "D2", "D3", "D4", "D5", "D6", "D7", "D8", "D9", "D10", "Kframe", "E"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("frame order changed:\n got %v\nwant %v", got, want)
	}
}

// 队列被控制帧塞满时来了一帧画面：控制帧一个都不能丢、顺序也不能变，
// 放不下的只能是这帧画面本身。
func TestDeskTrimVideoBacklogFullOfControlFrames(t *testing.T) {
	s := &deskSession{toBrowser: make(chan []byte, 8), done: make(chan struct{})}
	for i := 1; i <= 8; i++ {
		if !s.enqueueBrowser([]byte("D" + strconv.Itoa(i))) {
			t.Fatal("enqueue D failed")
		}
	}
	if !s.enqueueBrowser([]byte("Tdirty")) {
		t.Fatal("video enqueue on a full control queue must not report done")
	}
	var got []string
	for _, f := range drainToBrowser(s) {
		got = append(got, string(f))
	}
	if strings.Join(got, ",") != "D1,D2,D3,D4,D5,D6,D7,D8" {
		t.Fatalf("control frames lost or reordered: %v", got)
	}
}

// 画面与控制帧交错时，被淘汰的只能是排在前面的旧画面帧，其余帧保持原序。
func TestDeskTrimVideoBacklogDropsOnlyOldVideo(t *testing.T) {
	s := &deskSession{toBrowser: make(chan []byte, 32), done: make(chan struct{})}
	for _, f := range []string{"K1", "D1", "K2", "S1", "K3", "D2", "K4", "K5"} {
		s.toBrowser <- []byte(f)
	}
	s.trimVideoBacklog(3)
	var got []string
	for _, f := range drainToBrowser(s) {
		got = append(got, string(f))
	}
	// 最后 3 帧（D2,K4,K5）之前的画面帧 K1/K2/K3 被淘汰；D1、S1 原位保留。
	if strings.Join(got, ",") != "D1,S1,D2,K4,K5" {
		t.Fatalf("unexpected trim result: %v", got)
	}
}

// 录像按字节封顶：每帧最多 512KB、脏块差分帧全录时，只按帧数限制会让单个会话涨到 GB 级。
func TestDeskRecordingIsByteBounded(t *testing.T) {
	s := &deskSession{}
	frame := make([]byte, 512<<10)
	for i := 0; i < 400; i++ { // 400 × ~683KB(base64) ≈ 270MB，若不按字节封顶
		s.recordFrame("tiles", frame)
	}
	s.recMu.Lock()
	defer s.recMu.Unlock()
	total := 0
	for _, f := range s.recording {
		total += len(f.Data)
	}
	if total != s.recBytes {
		t.Fatalf("recBytes bookkeeping drifted: counted %d, tracked %d", total, s.recBytes)
	}
	if total > deskRecByteCap {
		t.Fatalf("recording holds %d bytes, cap %d", total, deskRecByteCap)
	}
	if len(s.recording) == 0 {
		t.Fatal("the newest frames must be kept")
	}
}

// 已结束会话的录像落盘后，内存里只留元数据；回放从文件读回。
func TestDeskArchiveDropsFramesAfterPersist(t *testing.T) {
	m := newDeskManager()
	m.setRecDir(t.TempDir())
	s := m.create("host-z", "zeta", "op", "1.1.1.1", "en")
	s.recordFrame("jpeg", []byte{1, 2, 3})
	id := s.id
	m.remove(id)
	m.mu.Lock()
	arch := m.archived[len(m.archived)-1]
	m.mu.Unlock()
	// archiveSession 已同步把帧放进内存；persistArchive 在后台执行。直接同步调用一次确认语义。
	m.persistArchive(deskArchive{Info: arch.Info, Recording: []deskRecordFrame{{Ts: 1, Type: "jpeg", Data: "AQID"}}})
	m.mu.Lock()
	inMem := m.archived[len(m.archived)-1].Recording
	m.mu.Unlock()
	if inMem != nil {
		t.Fatalf("frames should be released from memory after persist, still %d", len(inMem))
	}
	if got := m.getRecording(id); len(got) != 1 {
		t.Fatalf("replay must read frames back from the file, got %d", len(got))
	}
}

// 回放接口的会话 id 会拼进录像文件路径。ServeMux 会把 %2F 解码进路径参数：
// GET /api/v1/desktop/sessions/..%2Frecordings%2F<sid>/replay 曾能跨目录读到
// 终端录像（且绕过终端回放的二次验证）。
func TestDesktopReplayRejectsPathTraversal(t *testing.T) {
	base := t.TempDir()
	cfg, err := NewConfigStore(filepath.Join(base, "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), desk: newDeskManager(), term: newTermManager()}
	termDir := filepath.Join(base, "recordings")
	s.term.recDir = termDir
	s.desk.setRecDir(filepath.Join(base, "desktop-recordings"))
	_ = store.RegisterHost("host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_, _ = store.UpsertAuthenticated(shared.Report{HostID: "host-a", Hostname: "alpha", Fingerprint: "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	// 一份已结束的终端会话录像（与 persistRecording 写出的格式相同）。
	sid := termID()
	s.term.persistRecording(termArchive{
		info:      termSessionInfo{ID: sid, HostID: "host-a", Hostname: "alpha"},
		recording: []termRecordFrame{{Ts: 1, Type: "output", Data: "c2VjcmV0"}},
	})
	if _, err := os.Stat(filepath.Join(termDir, sid+".json")); err != nil {
		t.Fatalf("fixture not written: %v", err)
	}

	reqTermPW := false
	cfg.cfg.RequireTerminalPassword = &reqTermPW
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	tok := s.auth.issueSession("admin")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/desktop/sessions/{id}/replay", s.handleDesktopReplay)
	mux.HandleFunc("GET /api/v1/terminal/sessions/{id}/replay", s.handleTerminalReplay)

	for _, path := range []string{
		"/api/v1/desktop/sessions/..%2Frecordings%2F" + sid + "/replay",
		"/api/v1/desktop/sessions/..%5Crecordings%5C" + sid + "/replay",
		"/api/v1/terminal/sessions/..%2Fdesktop-recordings%2F" + sid + "/replay",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s: want 404, got %d body=%s", path, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "c2VjcmV0") {
			t.Fatalf("%s leaked another recording: %s", path, rr.Body.String())
		}
	}
	if _, ok := s.term.sessionHostID("../recordings/" + sid); ok {
		t.Fatal("termManager.sessionHostID must reject non-id input")
	}
	if got := s.term.readRecordingFile("../recordings/" + sid); got != nil {
		t.Fatal("termManager.readRecordingFile must reject non-id input")
	}
	if got := s.desk.getRecording("../recordings/" + sid); got != nil {
		t.Fatal("deskManager.getRecording must reject non-id input")
	}
}

// 桌面录像回放与终端回放、实时打开桌面一样，需要终端二次验证。
func TestDesktopReplayRequiresTerminalVerify(t *testing.T) {
	base := t.TempDir()
	cfg, err := NewConfigStore(filepath.Join(base, "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), desk: newDeskManager(), term: newTermManager()}
	s.desk.setRecDir(filepath.Join(base, "desk"))
	_ = store.RegisterHost("host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_, _ = store.UpsertAuthenticated(shared.Report{HostID: "host-a", Hostname: "alpha", Fingerprint: "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err := cfg.SetTerminalPassword("admin", "Term1nal!pass"); err != nil {
		t.Fatalf("set terminal password: %v", err)
	}
	tok := s.auth.issueSession("admin")
	sess := s.desk.create("host-a", "alpha", "op", "10.0.0.1", "zh")
	sess.recordFrame("meta", []byte(`{"w":1}`))

	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/desktop/sessions/"+sess.id+"/replay", nil)
		req.SetPathValue("id", sess.id)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rr := httptest.NewRecorder()
		s.handleDesktopReplay(rr, req)
		return rr
	}
	rr := call()
	if rr.Code != http.StatusForbidden {
		t.Fatalf("unverified replay: want 403, got %d body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body["code"] != "terminal_verify_required" {
		t.Fatalf("want code terminal_verify_required, got %q", body["code"])
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	s.auth.markTerminalVerified(req)
	if rr := call(); rr.Code != http.StatusOK {
		t.Fatalf("verified replay: want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
}
