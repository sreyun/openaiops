package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Desktop session recording (keyframes) for replay — similar to terminal archive.

type deskRecordFrame struct {
	Ts   int64  `json:"ts"`
	Type string `json:"type"` // meta|jpeg|h264
	Data string `json:"data"` // base64
}

type deskSessionInfo struct {
	ID         string `json:"id"`
	HostID     string `json:"host_id"`
	Hostname   string `json:"hostname"`
	Operator   string `json:"operator"`
	IP         string `json:"ip"`
	CreatedAt  int64  `json:"created_at"`
	Frames     int    `json:"frames"`
	Active     bool   `json:"active"`
	ChangeID   int64  `json:"change_id,omitempty"`
	IncidentID int64  `json:"incident_id,omitempty"`
}

type deskArchive struct {
	Info      deskSessionInfo   `json:"info"`
	Recording []deskRecordFrame `json:"recording"`

	// 不序列化：Recording 的 base64 总量，供内存预算淘汰。内存里的归档在落盘成功后
	// 只留元数据（Recording=nil），回放时从文件按需读回。
	bytes int
}

const deskArchiveCap = 50
const deskRecFrameCap = 3000

// deskRecByteCap 按字节（base64 后）限制单个会话的录像。只按帧数封顶时，每帧最多
// 512KB、每个脏块差分帧都录，一个会话就能到 GB 级；超出后丢最旧的帧。
const deskRecByteCap = 64 << 20

// deskArchiveMemByteCap 限制内存中已结束会话还留着的帧总量（尚未落盘 / 未配置录像目录）。
// 超出时先清掉最旧归档的帧：已落盘的从文件读回，未落盘的只能放弃。
const deskArchiveMemByteCap = 256 << 20

// validSessionID 报告 id 是否是 termID/deskID 生成的 24 位小写十六进制。
// 会话 id 会被拼进录像文件路径（<dir>/<id>.json），ServeMux 又会把 %2F 解码进路径参数，
// 不先校验就能用 "../recordings/<sid>" 跨目录读到别的录像。
func validSessionID(id string) bool {
	if len(id) != 24 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (s *deskSession) recordFrame(typ string, data []byte) {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	if len(s.recording) >= deskRecFrameCap {
		s.dropOldestFramesLocked(len(s.recording) / 10)
	}
	// Cap single frame size for JPEG/H264 chunk (store up to 512KB)
	if len(data) > 512<<10 {
		data = data[:512<<10]
	}
	enc := base64.StdEncoding.EncodeToString(data)
	s.recording = append(s.recording, deskRecordFrame{
		Ts:   time.Now().UnixMilli(),
		Type: typ,
		Data: enc,
	})
	s.recBytes += len(enc)
	for s.recBytes > deskRecByteCap && len(s.recording) > 1 {
		n := len(s.recording) / 10
		if n < 1 {
			n = 1
		}
		if n >= len(s.recording) {
			n = len(s.recording) - 1 // 最新一帧总要留下
		}
		s.dropOldestFramesLocked(n)
	}
}

// dropOldestFramesLocked 丢掉最旧的 n 帧并归还其字节预算。被丢的槽位先清零，
// 让帧数据立即可回收（只重切片的话底层数组仍引用着那些字符串）。调用方持有 recMu。
func (s *deskSession) dropOldestFramesLocked(n int) {
	if n <= 0 {
		return
	}
	if n > len(s.recording) {
		n = len(s.recording)
	}
	for i := 0; i < n; i++ {
		s.recBytes -= len(s.recording[i].Data)
		s.recording[i] = deskRecordFrame{}
	}
	s.recording = s.recording[n:]
	if s.recBytes < 0 {
		s.recBytes = 0
	}
}

func (m *deskManager) setRecDir(dir string) {
	m.mu.Lock()
	m.recDir = dir
	m.mu.Unlock()
}

func (m *deskManager) persistArchive(a deskArchive) {
	m.mu.Lock()
	dir := m.recDir
	m.mu.Unlock()
	if dir == "" || !validSessionID(a.Info.ID) || len(a.Recording) == 0 {
		return
	}
	_ = os.MkdirAll(dir, 0o750)
	b, err := json.Marshal(a)
	if err != nil {
		return
	}
	// A unique temp file per write: the background persist started by
	// archiveSession and a later persist of the same session used one fixed
	// "<id>.json.tmp", so concurrent writers clobbered each other and, on
	// Windows, one rename failed and the frames stayed in memory.
	path := filepath.Join(dir, a.Info.ID+".json")
	f, err := os.CreateTemp(dir, a.Info.ID+".*.json.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = os.Chmod(tmp, 0o600)
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
		return
	}
	// 落盘成功：内存里只留元数据，回放时从文件读回，避免 50 份完整录像常驻内存。
	m.mu.Lock()
	for i := range m.archived {
		if m.archived[i].Info.ID == a.Info.ID {
			m.archived[i].Recording = nil
			m.archived[i].bytes = 0
		}
	}
	m.mu.Unlock()
}

func (m *deskManager) archiveSession(s *deskSession) {
	s.recMu.Lock()
	rec := make([]deskRecordFrame, len(s.recording))
	copy(rec, s.recording)
	recBytes := s.recBytes
	s.recMu.Unlock()
	if len(rec) == 0 {
		return
	}
	arch := deskArchive{
		Info: deskSessionInfo{
			ID: s.id, HostID: s.hostID, Hostname: s.hostname,
			Operator: s.operator, IP: s.ip, CreatedAt: s.createdAt,
			Frames: len(rec), Active: false,
			ChangeID: s.changeID, IncidentID: s.incidentID,
		},
		Recording: rec,
		bytes:     recBytes,
	}
	m.mu.Lock()
	m.archived = append(m.archived, arch)
	if len(m.archived) > deskArchiveCap {
		m.archived = m.archived[len(m.archived)-deskArchiveCap:]
	}
	m.trimArchiveMemoryLocked()
	m.mu.Unlock()
	go m.persistArchive(arch)
}

// trimArchiveMemoryLocked 让内存中归档帧的总量不超过 deskArchiveMemByteCap：从最旧的
// 归档开始清帧（只保留元数据）。最新那份始终保留，保证刚结束的会话立即可回放。
// 调用方持有 m.mu。
func (m *deskManager) trimArchiveMemoryLocked() {
	total := 0
	for _, a := range m.archived {
		total += a.bytes
	}
	for i := 0; i < len(m.archived)-1 && total > deskArchiveMemByteCap; i++ {
		if m.archived[i].Recording == nil {
			continue
		}
		total -= m.archived[i].bytes
		m.archived[i].Recording = nil
		m.archived[i].bytes = 0
	}
}

func (m *deskManager) listSessions() []deskSessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]deskSessionInfo, 0, len(m.sessions)+len(m.archived))
	for _, s := range m.sessions {
		s.recMu.Lock()
		n := len(s.recording)
		s.recMu.Unlock()
		out = append(out, deskSessionInfo{
			ID: s.id, HostID: s.hostID, Hostname: s.hostname,
			Operator: s.operator, IP: s.ip, CreatedAt: s.createdAt,
			Frames: n, Active: true,
			ChangeID: s.changeID, IncidentID: s.incidentID,
		})
	}
	for i := len(m.archived) - 1; i >= 0; i-- {
		out = append(out, m.archived[i].Info)
	}
	return out
}

func (m *deskManager) getRecording(id string) []deskRecordFrame {
	if !validSessionID(id) {
		return nil
	}
	m.mu.Lock()
	if s := m.sessions[id]; s != nil {
		s.recMu.Lock()
		rec := make([]deskRecordFrame, len(s.recording))
		copy(rec, s.recording)
		s.recMu.Unlock()
		m.mu.Unlock()
		return rec
	}
	for _, a := range m.archived {
		if a.Info.ID == id && a.Recording != nil {
			m.mu.Unlock()
			return a.Recording
		}
	}
	dir := m.recDir
	m.mu.Unlock()
	if dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil
	}
	var a deskArchive
	if json.Unmarshal(b, &a) != nil {
		return nil
	}
	return a.Recording
}

// sessionHostID resolves the host bound to a desktop session (live, memory
// archive, or on-disk archive). Used to enforce host-scope RBAC on list/replay
// the same way open/WS already call requireHostAccess.
func (m *deskManager) sessionHostID(id string) (string, bool) {
	if m == nil || !validSessionID(id) {
		return "", false
	}
	m.mu.Lock()
	if s := m.sessions[id]; s != nil && s.hostID != "" {
		hid := s.hostID
		m.mu.Unlock()
		return hid, true
	}
	for _, a := range m.archived {
		if a.Info.ID == id && a.Info.HostID != "" {
			hid := a.Info.HostID
			m.mu.Unlock()
			return hid, true
		}
	}
	dir := m.recDir
	m.mu.Unlock()
	if dir == "" {
		return "", false
	}
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return "", false
	}
	var a deskArchive
	if json.Unmarshal(b, &a) != nil || a.Info.HostID == "" {
		return "", false
	}
	return a.Info.HostID, true
}

func (s *Server) handleListDesktopSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.filterDeskSessionsForUser(r, s.desk.listSessions()))
}

func (s *Server) handleDesktopReplay(w http.ResponseWriter, r *http.Request) {
	// 屏幕录像和终端回放一样会暴露别的运维人员会话里的敏感内容，
	// 与终端回放、实时打开桌面一致，要求终端二次验证。
	if verified, _ := s.auth.isTerminalVerified(r); !verified {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": Tr(r, "terminal_auth.terminal_verify_required"), "code": "terminal_verify_required"})
		return
	}
	id := r.PathValue("id")
	if !validSessionID(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.session_gone")})
		return
	}
	hostID, ok := s.desk.sessionHostID(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.session_gone")})
		return
	}
	// Live open/WS already requireHostAccess; replay must too — otherwise a
	// scoped operator can pull screen frames for any host by session id.
	if !s.requireHostAccess(w, r, hostID) {
		return
	}
	frames := s.desk.getRecording(id)
	if frames == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.session_gone")})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "frames": frames})
}
