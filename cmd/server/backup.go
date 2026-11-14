package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// RetentionConfig controls daily cleanup windows (days). Zero = use defaults.
type RetentionConfig struct {
	AuditDays        int `json:"audit_days,omitempty"`         // audit_log + events
	AlertHistoryDays int `json:"alert_history_days,omitempty"` // alert_history
	ContentAuditDays int `json:"content_audit_days,omitempty"` // content_audit
	MemoryDays       int `json:"memory_days,omitempty"`        // soft age for memory cleanup
	NetFlowMonths    int `json:"netflow_months,omitempty"`     // drop partitions older than N months
	AICallDays       int `json:"ai_call_days,omitempty"`       // AI 调用与人工反馈观测
	// OpsHistoryDays 覆盖会话 / Run / 剧本与自愈执行 / Trap / 硬件与 Hyper-V 事件等
	// 可再生的运行历史。这些表此前没有任何清理，是 PG 无界增长的主要来源之一。
	OpsHistoryDays int `json:"ops_history_days,omitempty"`
}

func (r RetentionConfig) withDefaults() RetentionConfig {
	if r.AuditDays <= 0 {
		r.AuditDays = 180
	}
	if r.AlertHistoryDays <= 0 {
		r.AlertHistoryDays = 90
	}
	if r.ContentAuditDays <= 0 {
		r.ContentAuditDays = 30
	}
	if r.MemoryDays <= 0 {
		r.MemoryDays = 365
	}
	if r.NetFlowMonths <= 0 {
		r.NetFlowMonths = 12
	}
	if r.AICallDays <= 0 {
		r.AICallDays = 365
	}
	if r.OpsHistoryDays <= 0 {
		r.OpsHistoryDays = 90
	}
	return r
}

// BackupConfig schedules PostgreSQL dumps via pg_dump.
type BackupConfig struct {
	Enabled     bool               `json:"enabled"`
	DailyAt     string             `json:"daily_at,omitempty"` // HH:MM local, default 02:30
	RetainCount int                `json:"retain_count,omitempty"`
	Dir         string             `json:"dir,omitempty"` // override AIOPS_BACKUP_DIR
	Remote      BackupRemoteConfig `json:"remote,omitempty"`
	// 灾备的另一半：时序与录像。默认关闭是刻意的——导出时序会占磁盘，
	// 得让运维明确知道自己开了什么。见 backup_full.go。
	IncludeVM         bool `json:"include_vm,omitempty"`
	VMDays            int  `json:"vm_days,omitempty"` // 导出最近 N 天时序，默认 90
	IncludeRecordings bool `json:"include_recordings,omitempty"`
}

func (b BackupConfig) withDefaults() BackupConfig {
	if b.DailyAt == "" {
		b.DailyAt = "02:30"
	}
	if b.RetainCount <= 0 {
		b.RetainCount = 14
	}
	if b.VMDays <= 0 {
		b.VMDays = 90
	}
	return b
}

type BackupMeta struct {
	ID        string `json:"id"`
	CreatedAt int64  `json:"created_at"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Operator  string `json:"operator"`
	Path      string `json:"path"`
	Note      string `json:"note,omitempty"`
}

func (cs *ConfigStore) Retention() RetentionConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg.Retention.withDefaults()
}

func (cs *ConfigStore) BackupCfg() BackupConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.cfg.Backup.withDefaults()
}

func (cs *ConfigStore) CmdPolicy() CmdPolicyConfig {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	p := cs.cfg.CmdPolicy
	p.Mode = normalizeCmdPolicyMode(p.Mode)
	return p
}

func (cs *ConfigStore) SetRetention(r RetentionConfig) error {
	cs.mu.Lock()
	cs.cfg.Retention = r.withDefaults()
	cs.mu.Unlock()
	return cs.save()
}

func (cs *ConfigStore) SetBackupCfg(b BackupConfig) error {
	cs.mu.Lock()
	// Preserve remote secret when blank/masked.
	if b.Remote.SecretKey == "" || strings.Contains(b.Remote.SecretKey, "****") {
		b.Remote.SecretKey = cs.cfg.Backup.Remote.SecretKey
	}
	if b.Remote.AccessKey == "" || strings.Contains(b.Remote.AccessKey, "****") {
		b.Remote.AccessKey = cs.cfg.Backup.Remote.AccessKey
	}
	cs.cfg.Backup = b.withDefaults()
	cs.mu.Unlock()
	return cs.save()
}

func (cs *ConfigStore) SetCmdPolicy(p CmdPolicyConfig) error {
	// "Strict" / " advisory " / 未知值：统一归一，未知按 strict（失败即关闭）。
	p.Mode = normalizeCmdPolicyMode(p.Mode)
	cs.mu.Lock()
	cs.cfg.CmdPolicy = p
	cs.mu.Unlock()
	return cs.save()
}

func backupDir(cfg BackupConfig) string {
	if d := strings.TrimSpace(cfg.Dir); d != "" {
		return d
	}
	if d := strings.TrimSpace(os.Getenv("AIOPS_BACKUP_DIR")); d != "" {
		return d
	}
	return filepath.Join(".", "backups")
}

// backupCreateMu serializes stamp allocation + O_EXCL reservation only (not the
// long-running dump/export). Without unique stamps, a manual click colliding with
// the daily scheduler in the same wall-clock second shared one second-precision
// filename, and O_TRUNC / pg_dump --file silently destroyed the other writer's
// artifact while both returned success.
var (
	backupCreateMu sync.Mutex
	backupStampSeq uint32
	// pgRestoreMu admits one online PostgreSQL restore at a time.
	pgRestoreMu sync.Mutex
)

// uniqueBackupStamp returns a filesystem-safe stamp that stays unique under concurrent
// callers even when wall-clock seconds collide. Format: YYYYMMDD-HHMMSS-<seq6>.
// Caller must hold backupCreateMu.
func uniqueBackupStamp() string {
	n := backupStampSeq
	backupStampSeq++
	now := time.Now()
	return fmt.Sprintf("%s-%06d", now.Format("20060102-150405"), (uint32(now.Nanosecond()/1000)+n)%1000000)
}

// reserveBackupArtifact creates an exclusive empty file under dir named
// prefix+stamp+suffix and returns (id, path). Holds the mutex only for the
// reservation so concurrent PG/VM/recordings backups can run in parallel safely.
func reserveBackupArtifact(dir, prefix, suffix string) (id, path string, err error) {
	backupCreateMu.Lock()
	defer backupCreateMu.Unlock()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "", err
	}
	for attempt := 0; attempt < 8; attempt++ {
		id = prefix + uniqueBackupStamp() + suffix
		path = filepath.Join(dir, id)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return id, path, nil
		}
		if !os.IsExist(err) {
			return "", "", err
		}
	}
	return "", "", fmt.Errorf("预占备份文件失败: exhausted unique names")
}

// pgToolStatus probes one PostgreSQL client tool (pg_dump / pg_restore) so the
// UI can surface availability before the user triggers a backup/restore.
func pgToolStatus(tool string) map[string]any {
	out := map[string]any{tool + "_ok": false}
	path, err := exec.LookPath(tool)
	if err != nil {
		out[tool+"_error"] = pgToolMissingHint(tool)
		return out
	}
	out[tool+"_path"] = path
	if b, err := exec.Command(path, "--version").CombinedOutput(); err == nil {
		out[tool+"_version"] = strings.TrimSpace(string(b))
	}
	out[tool+"_ok"] = true
	return out
}

// pgToolMissingHint returns an actionable hint depending on the deployment mode.
func pgToolMissingHint(tool string) string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return fmt.Sprintf("容器内未找到 %s，请更新服务端镜像（新版镜像已内置 PostgreSQL 客户端工具）", tool)
	}
	return fmt.Sprintf("未找到 %s，请安装 PostgreSQL 客户端工具（如 Debian: apt install postgresql-client，CentOS: yum install postgresql）", tool)
}

// backupToolsStatus aggregates client tool availability for the settings UI.
func backupToolsStatus() map[string]any {
	out := map[string]any{}
	for k, v := range pgToolStatus("pg_dump") {
		out[k] = v
	}
	for k, v := range pgToolStatus("pg_restore") {
		out[k] = v
	}
	return out
}

// backupLedgerRows reads every backup_meta row, newest first (no LIMIT: prune
// and restore must see the whole ledger, not just the newest 100 rows).
func (s *Server) backupLedgerRows() ([]BackupMeta, error) {
	if s.pg == nil {
		return nil, fmt.Errorf("PostgreSQL 未启用")
	}
	rows, err := s.pg.db.Query(`SELECT id, created_at, size_bytes, sha256, operator, path, note FROM backup_meta ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BackupMeta
	for rows.Next() {
		var m BackupMeta
		if err := rows.Scan(&m.ID, &m.CreatedAt, &m.SizeBytes, &m.SHA256, &m.Operator, &m.Path, &m.Note); err != nil {
			return out, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// listBackups returns every restorable backup artifact, newest first: the
// backup_meta ledger rows whose file still exists, merged with artifacts found
// in the backup directory that the ledger does not know about.
//
// Ledger-only listing lost backups in two common ways: an online restore puts
// the ledger back to the dump's contents (every backup taken after that dump
// vanished from the UI and was never pruned again), and a failed INSERT left a
// file on disk that nothing listed.
func (s *Server) listBackups() ([]BackupMeta, error) {
	if s.pg == nil {
		return nil, fmt.Errorf("PostgreSQL 未启用")
	}
	ledger, lerr := s.backupLedgerRows()
	if lerr != nil {
		// table may not exist yet on very old failed migrate — fall back to filesystem
		slog.Warn("读取备份台账失败，回落为按备份目录列出", "err", lerr)
	}
	fsList, ferr := s.listBackupsFS()
	if lerr != nil {
		return fsList, ferr
	}
	if ferr != nil {
		slog.Warn("扫描备份目录失败，仅按台账列出", "err", ferr)
	}
	seen := make(map[string]bool, len(ledger))
	out := make([]BackupMeta, 0, len(ledger)+len(fsList))
	for _, m := range ledger {
		if _, err := os.Stat(m.Path); err != nil {
			continue // 文件已不在：下载/还原都会失败，也不该占保留名额
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	for _, m := range fsList {
		if !seen[m.ID] {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

// recordBackupMeta upserts one ledger row; a failure is logged instead of being
// discarded (the artifact is still listed from the backup directory).
func (s *Server) recordBackupMeta(meta BackupMeta) {
	if s.pg == nil {
		return
	}
	if _, err := s.pg.db.Exec(`INSERT INTO backup_meta(id, created_at, size_bytes, sha256, operator, path, note)
		VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO UPDATE SET size_bytes=EXCLUDED.size_bytes, sha256=EXCLUDED.sha256`,
		meta.ID, meta.CreatedAt, meta.SizeBytes, meta.SHA256, meta.Operator, meta.Path, meta.Note); err != nil {
		slog.Warn("写入备份台账失败（文件仍可在备份目录中找到）", "id", meta.ID, "err", err)
	}
}

// restoreBackupLedger re-inserts ledger rows captured before an online restore
// (the restored dump carries the ledger as of its own creation time). Rows the
// restored ledger already has are left untouched.
func (s *Server) restoreBackupLedger(rows []BackupMeta) {
	if s.pg == nil {
		return
	}
	for _, m := range rows {
		if _, err := os.Stat(m.Path); err != nil {
			continue
		}
		if _, err := s.pg.db.Exec(`INSERT INTO backup_meta(id, created_at, size_bytes, sha256, operator, path, note)
			VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
			m.ID, m.CreatedAt, m.SizeBytes, m.SHA256, m.Operator, m.Path, m.Note); err != nil {
			slog.Warn("还原后补写备份台账失败", "id", m.ID, "err", err)
		}
	}
}

// isManagedBackupID reports whether id is an artifact this server produced
// (aiops-pg- / aiops-vm- / aiops-rec- prefix). Retention only ever deletes
// those: a dump an operator copied into the directory by hand stays listed and
// restorable, but is not ours to prune.
func isManagedBackupID(id string) bool {
	return strings.HasPrefix(id, backupPrefixPG) || strings.HasPrefix(id, backupPrefixVM) ||
		strings.HasPrefix(id, backupPrefixRec)
}

func (s *Server) listBackupsFS() ([]BackupMeta, error) {
	dir := backupDir(s.cfg.BackupCfg())
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []BackupMeta
	for _, e := range ents {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), ".dump") ||
			strings.HasSuffix(e.Name(), ".native.gz") || strings.HasSuffix(e.Name(), ".tar.gz")) {
			continue
		}
		info, _ := e.Info()
		var sz int64
		var mod time.Time
		if info != nil {
			sz = info.Size()
			mod = info.ModTime()
		}
		out = append(out, BackupMeta{
			ID: e.Name(), CreatedAt: mod.Unix(), SizeBytes: sz,
			Path: filepath.Join(dir, e.Name()), Operator: "fs",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

func (s *Server) createPGBackup(operator, note string) (BackupMeta, error) {
	return s.createPGBackupProtect(operator, note, "")
}

// createPGBackupProtect is createPGBackup with a restore-target id that prune
// must never delete. Used by restorePGBackup: the safety dump is a new file that
// can push the fleet over RetainCount, and without protection the dump about to
// be restored is the oldest postgres artifact — prune would os.Remove it, then
// DROP DATABASE succeeds and pg_restore fails on a missing path (empty DB).
func (s *Server) createPGBackupProtect(operator, note, protectID string) (BackupMeta, error) {
	dsn := strings.TrimSpace(os.Getenv("AIOPS_POSTGRES_DSN"))
	if dsn == "" {
		s.cfg.mu.RLock()
		dsn = s.cfg.cfg.PostgresDSN
		s.cfg.mu.RUnlock()
	}
	if dsn == "" {
		return BackupMeta{}, fmt.Errorf("未配置 PostgreSQL DSN")
	}
	cfg := s.cfg.BackupCfg()
	if _, err := exec.LookPath("pg_dump"); err != nil {
		return BackupMeta{}, fmt.Errorf("%s（备份目录：%s）", pgToolMissingHint("pg_dump"), backupDir(cfg))
	}
	dir := backupDir(cfg)
	id, path, err := reserveBackupArtifact(dir, backupPrefixPG, ".dump")
	if err != nil {
		return BackupMeta{}, err
	}
	cmd := exec.Command("pg_dump", "--format=custom", "--file", path, dsn)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(path)
		return BackupMeta{}, fmt.Errorf("pg_dump 失败: %v (%s)", err, truncateRunes(string(out), 400))
	}
	sum, size, err := fileSHA256(path)
	if err != nil {
		return BackupMeta{}, err
	}
	meta := BackupMeta{
		ID: id, CreatedAt: time.Now().Unix(), SizeBytes: size,
		SHA256: sum, Operator: operator, Path: path, Note: note,
	}
	s.recordBackupMeta(meta)
	if cfg.Remote.Enabled {
		if err := s.uploadBackupRemote(path, id, sum, size); err != nil {
			slog.Error("remote backup upload failed", "err", err, "id", id)
			meta.Note = strings.TrimSpace(meta.Note + " remote_upload_error:" + err.Error())
		} else if meta.Note == "" {
			meta.Note = "remote_ok"
		} else {
			meta.Note += ";remote_ok"
		}
	}
	s.pruneBackupsExcept(cfg.RetainCount, protectID)
	return meta, nil
}

// pruneBackups 按**种类**各留 retain 份。混在一起排序会出现"新做的 VM 备份被一串
// PG 备份挤出保留窗口"——那等于时序备份开了等于没开。
func (s *Server) pruneBackups(retain int) {
	s.pruneBackupsExcept(retain, "")
}

// pruneBackupsExcept is pruneBackups with an optional id that must survive even
// when it falls outside the retain window (the dump a restore is about to read).
func (s *Server) pruneBackupsExcept(retain int, protectID string) {
	if retain <= 0 {
		return
	}
	protectID = strings.TrimSpace(protectID)
	list, err := s.listBackups()
	if err != nil {
		// 台账读不到（PG 未就绪/表还没建）不该让保留策略整个失效——
		// 备份文件本身在盘上，按文件系统裁剪照样是对的。
		if list, err = s.listBackupsFS(); err != nil {
			return
		}
	}
	kept := map[string]int{}
	for _, m := range list { // listBackups 已按 created_at 倒序，且不再截断到最新 100 条
		if protectID != "" && m.ID == protectID {
			continue
		}
		if !isManagedBackupID(m.ID) {
			continue // 手工放进目录的归档：列出、可还原，但不归保留策略删除
		}
		kind := backupKindOf(m.ID)
		kept[kind]++
		if kept[kind] <= retain {
			continue
		}
		_ = os.Remove(m.Path)
		if s.pg != nil {
			_, _ = s.pg.db.Exec(`DELETE FROM backup_meta WHERE id=$1`, m.ID)
		}
	}
}

// verifyBackupArtifact checks the file still matches the checksum recorded when
// the backup was taken (rows found only in the backup directory have none).
func verifyBackupArtifact(meta BackupMeta) error {
	want := strings.TrimSpace(meta.SHA256)
	if want == "" {
		return nil
	}
	sum, _, err := fileSHA256(meta.Path)
	if err != nil {
		return fmt.Errorf("读取备份文件失败: %w", err)
	}
	if !strings.EqualFold(sum, want) {
		return fmt.Errorf("备份文件校验和与台账不一致（台账 %.12s…，实际 %.12s…），文件可能已损坏或被替换，已中止还原", want, sum)
	}
	return nil
}

// pgRestoreListCheck confirms path is a readable pg_dump custom-format archive
// (pg_restore --list only reads the table of contents).
func pgRestoreListCheck(path string) error {
	out, err := exec.Command("pg_restore", "--list", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("备份文件不是可读取的 pg_dump 归档，已中止还原: %v (%s)", err, truncateRunes(strings.TrimSpace(string(out)), 300))
	}
	return nil
}

// restorePGBackup restores a custom-format dump into a fresh database.
//
// The legacy approach (pg_restore --clean --if-exists into the live DB) fails on
// partitioned tables: clean-mode DROP CONSTRAINT statements against partition
// children are rejected. The first fix dropped and re-created the live database
// and loaded it in place, but the server kept writing while pg_restore ran:
// audit/event/alert/flow inserts landed in the half-loaded tables with BIGSERIAL
// ids from sequences SEQUENCE SET had not advanced yet, the post-data
// "ADD CONSTRAINT …_pkey" then collided, --exit-on-error aborted, and the result
// was a half-restored database without primary keys.
//
// Now the dump is loaded into a scratch database nobody else connects to. Only
// after pg_restore succeeded is the live database dropped (WITH FORCE) and the
// scratch one renamed into place; a failed pg_restore leaves the live database
// untouched. The artifact is validated and a safety dump taken before anything.
func (s *Server) restorePGBackup(id, operator string) error {
	// Two overlapping restores would race on the safety dump, the scratch
	// database and the swap; refuse the second instead of interleaving them.
	if !pgRestoreMu.TryLock() {
		return fmt.Errorf("已有一个还原正在进行，请等待其完成")
	}
	defer pgRestoreMu.Unlock()
	list, err := s.listBackups()
	if err != nil {
		return err
	}
	var meta *BackupMeta
	for i := range list {
		if list[i].ID == id {
			meta = &list[i]
			break
		}
	}
	if meta == nil {
		return fmt.Errorf("备份不存在")
	}
	// 时序/录像备份不是 pg_dump 产物，喂给 pg_restore 只会得到一条难懂的报错，
	// 而这条路径**会先删库**——必须在删库之前拦住。
	if backupKindOf(meta.ID) != "postgres" {
		return fmt.Errorf("该备份是 %s 类型，不能用 PostgreSQL 还原流程；请按 docs/DEPLOY_GUIDE.md 的对应章节还原", backupKindOf(meta.ID))
	}
	if _, err := os.Stat(meta.Path); err != nil {
		return fmt.Errorf("备份文件缺失: %w", err)
	}
	if _, err := exec.LookPath("pg_restore"); err != nil {
		return fmt.Errorf("%s", pgToolMissingHint("pg_restore"))
	}
	dsn := strings.TrimSpace(os.Getenv("AIOPS_POSTGRES_DSN"))
	if dsn == "" {
		s.cfg.mu.RLock()
		dsn = s.cfg.cfg.PostgresDSN
		s.cfg.mu.RUnlock()
	}
	if strings.TrimSpace(dsn) == "" {
		return fmt.Errorf("未配置 PostgreSQL DSN")
	}
	// 0) 先确认能定位维护库、且还原目标确实是一份完好的 pg_dump 归档——
	//    这些都应在打保护性备份、动任何库之前失败。
	maint, dbName, err := pgSplitMaintenanceDSN(dsn)
	if err != nil {
		return err
	}
	if err := verifyBackupArtifact(*meta); err != nil {
		return err
	}
	if err := pgRestoreListCheck(meta.Path); err != nil {
		return err
	}
	// 1) 破坏性操作前先打一份保护性备份，还原失败也能找回当前状态。
	//    Protect the restore target id: safety dump + RetainCount prune must not
	//    delete the file we are about to feed to pg_restore (see createPGBackupProtect).
	safety, err := s.createPGBackupProtect(operator, "pre-restore safety backup", id)
	if err != nil {
		return fmt.Errorf("还原前保护性备份失败（已中止还原）: %w", err)
	}
	// Re-check after prune: if the target vanished we must abort BEFORE drop.
	if _, err := os.Stat(meta.Path); err != nil {
		return fmt.Errorf("还原目标备份在保护性备份后不可读（已中止删库）: %w", err)
	}
	// 2) 还原进一个只有 pg_restore 连接的临时库；在线库此时完全不动，服务端照常读写。
	scratch := pgRestoreScratchName(dbName, time.Now())
	scratchDSN, err := pgDSNWithDatabase(dsn, scratch)
	if err != nil {
		return err
	}
	if err := pgCreateDatabase(maint, scratch); err != nil {
		return fmt.Errorf("创建临时还原库失败（当前数据库未改动）: %w", err)
	}
	cmd := exec.Command("pg_restore", "--no-owner", "--exit-on-error", "--dbname", scratchDSN, meta.Path)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		if derr := pgDropDatabase(maint, scratch); derr != nil {
			slog.Warn("清理临时还原库失败，请手动删除", "database", scratch, "err", derr)
		}
		return fmt.Errorf("pg_restore 失败（当前数据库未改动）: %v (%s)", err, truncateRunes(string(out), 600))
	}
	// 3) 被还原的转储里只有它自己那一刻的备份台账；先记下当前台账，换库后补回，
	//    否则那之后做的所有备份都会从列表里消失、也不再参与保留裁剪。
	ledger, lerr := s.backupLedgerRows()
	if lerr != nil {
		slog.Warn("读取备份台账失败，还原后仅按备份目录列出", "err", lerr)
	}
	// 4) 换库前冻结周期刷写，并等正在进行的那一轮刷完：换库之后再把还原前的内存镜像
	//    写进新库，要么覆盖刚还原的行，要么因写缓存陈旧而跳过该写的行。
	wasSuspended := freezePGFlushForRestore()
	if liveIntact, err := pgSwapDatabase(maint, dbName, scratch); err != nil {
		if liveIntact {
			if !wasSuspended {
				pgFlushSuspended.Store(false) // 在线库没动过，内存与它仍一致，可以继续刷写
			}
			if derr := pgDropDatabase(maint, scratch); derr != nil {
				slog.Warn("清理临时还原库失败，请手动删除", "database", scratch, "err", derr)
			}
			return fmt.Errorf("替换数据库失败（当前数据库未改动）: %w", err)
		}
		return fmt.Errorf("原数据库已删除，但临时还原库 %q 重命名为 %q 失败：还原后的数据完整保存在 %q 中，请在维护库执行 ALTER DATABASE %s RENAME TO %s 后重启服务端: %w",
			scratch, dbName, scratch, pqQuoteIdent(scratch), pqQuoteIdent(dbName), err)
	}
	// 5) 补回台账（含本次保护性备份），并清空写去重缓存；周期刷写保持冻结直到重启。
	if s.pg != nil {
		// Idle pooled connections were terminated by DROP … WITH (FORCE); close
		// them so the writes below get fresh connections to the restored DB.
		s.pg.dropIdleConns()
		s.restoreBackupLedger(ledger)
		s.recordBackupMeta(safety)
		// Online restore leaves the process's write-dedup cache pointing at the
		// pre-restore world; drop it so nothing trusts stale hashes.
		s.pg.resetWriteCache()
	}
	slog.Info("PostgreSQL restore completed (scratch database swap)", "backup", id, "operator", operator)
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: operator, Message: "从备份还原 PostgreSQL（删库重建）：" + id})
	return nil
}

// pgSplitMaintenanceDSN splits a postgres:// DSN into (maintenance DSN pointing
// at the "postgres" database, target database name).
func pgSplitMaintenanceDSN(dsn string) (maint string, dbName string, err error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return "", "", err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", "", fmt.Errorf("仅支持 postgres:// 形式的 DSN（当前 scheme=%q），无法定位维护库", u.Scheme)
	}
	dbName = strings.TrimPrefix(u.Path, "/")
	if dbName == "" {
		return "", "", fmt.Errorf("DSN 未包含目标数据库名")
	}
	mu := *u
	mu.Path = "/postgres"
	return mu.String(), dbName, nil
}

// pgDSNWithDatabase returns dsn (postgres:// form) pointed at database name.
func pgDSNWithDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return "", err
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", fmt.Errorf("仅支持 postgres:// 形式的 DSN（当前 scheme=%q）", u.Scheme)
	}
	u.Path = "/" + name
	u.RawPath = ""
	return u.String(), nil
}

// pgMaxIdentLen is PostgreSQL's NAMEDATALEN-1: longer database names are
// silently truncated by the server, which would break the rename step.
const pgMaxIdentLen = 63

// pgRestoreScratchName is the temporary database an online restore loads into:
// <db>_restore_<stamp>, with the <db> part cut (at a rune boundary) so the
// whole name stays within 63 bytes.
func pgRestoreScratchName(dbName string, now time.Time) string {
	suffix := "_restore_" + now.Format("20060102150405")
	prefix := dbName
	for len(prefix)+len(suffix) > pgMaxIdentLen {
		r := []rune(prefix)
		if len(r) == 0 {
			break
		}
		prefix = string(r[:len(r)-1])
	}
	return prefix + suffix
}

// pgMaintExec runs fn against the "postgres" maintenance database.
func pgMaintExec(maint string, fn func(ctx context.Context, db *sql.DB) error) error {
	db, err := sql.Open("postgres", maint)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("连接维护库失败: %w", err)
	}
	return fn(ctx, db)
}

func pgCreateDatabase(maint, name string) error {
	return pgMaintExec(maint, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, "CREATE DATABASE "+pqQuoteIdent(name))
		return err
	})
}

func pgDropDatabase(maint, name string) error {
	return pgMaintExec(maint, func(ctx context.Context, db *sql.DB) error {
		return pgDropDatabaseCtx(ctx, db, name)
	})
}

// pgDropDatabaseCtx drops name. WITH (FORCE) (PG≥13) terminates remaining
// sessions — including this server's own pool, which reconnects lazily. Older
// servers reject the syntax; there the sessions are terminated first and a
// plain DROP is attempted (it still fails if a client reconnects in between).
func pgDropDatabaseCtx(ctx context.Context, db *sql.DB, name string) error {
	qi := pqQuoteIdent(name)
	_, err := db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qi+" WITH (FORCE)")
	if err == nil {
		return nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "syntax error") {
		return err
	}
	_, _ = db.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
	_, err = db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qi)
	return err
}

// pgSwapDatabase replaces live with scratch: DROP live, then RENAME scratch to
// live. liveIntact reports whether live still exists when an error is returned
// (the DROP failed, so nothing was lost) — otherwise the restored data sits in
// scratch and only the rename is left to do.
func pgSwapDatabase(maint, live, scratch string) (liveIntact bool, err error) {
	liveIntact = true
	err = pgMaintExec(maint, func(ctx context.Context, db *sql.DB) error {
		// Nobody should be connected to the scratch DB once pg_restore exited;
		// make sure, since RENAME refuses while sessions exist.
		_, _ = db.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, scratch)
		if err := pgDropDatabaseCtx(ctx, db, live); err != nil {
			return fmt.Errorf("删除原数据库失败: %w", err)
		}
		liveIntact = false
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			if _, lastErr = db.ExecContext(ctx, "ALTER DATABASE "+pqQuoteIdent(scratch)+" RENAME TO "+pqQuoteIdent(live)); lastErr == nil {
				return nil
			}
			_, _ = db.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, scratch)
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(time.Second):
			}
		}
		return lastErr
	})
	return liveIntact, err
}

// pqQuoteIdent quotes an SQL identifier (pgx-style, no external dependency).
func pqQuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func maskEmail(s string) string {
	s = strings.TrimSpace(s)
	at := strings.IndexByte(s, '@')
	if at <= 1 {
		return "***"
	}
	return s[:1] + "***" + s[at:]
}

func maskPhone(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 7 {
		return "***"
	}
	return s[:3] + "****" + s[len(s)-4:]
}

var backupSchedOnce sync.Once

func (s *Server) startBackupScheduler() {
	backupSchedOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			var lastDay, warnedDailyAt string
			for range ticker.C {
				cfg := s.cfg.BackupCfg()
				if !cfg.Enabled {
					continue
				}
				now := time.Now()
				// Configs saved before daily_at was validated may hold "2:30" etc.,
				// which never equals Format("15:04"). Normalise; fall back to the
				// default rather than silently never running.
				want, ok := normalizeBackupDailyAt(cfg.DailyAt)
				if !ok || want == "" {
					if warnedDailyAt != cfg.DailyAt {
						warnedDailyAt = cfg.DailyAt
						slog.Warn("备份计划的每日时刻无效，按默认 02:30 执行", "daily_at", cfg.DailyAt)
					}
					want = "02:30"
				}
				hhmm := now.Format("15:04")
				day := now.Format("2006-01-02")
				if hhmm == want && lastDay != day {
					lastDay = day
					if _, err := s.createPGBackup("scheduler", "scheduled"); err != nil {
						slog.Error("scheduled PG backup failed", "err", err)
					} else {
						slog.Info("scheduled PG backup ok")
					}
					if cfg.IncludeVM {
						if m, err := s.createVMBackup("scheduler", "scheduled"); err != nil {
							slog.Error("定时时序备份失败", "err", err)
						} else {
							slog.Info("定时时序备份完成", "id", m.ID, "size", m.SizeBytes)
						}
					}
					if cfg.IncludeRecordings {
						if m, err := s.createRecordingsBackup("scheduler", "scheduled"); err != nil {
							slog.Error("定时录像备份失败", "err", err)
						} else {
							slog.Info("定时录像备份完成", "id", m.ID, "size", m.SizeBytes)
						}
					}
				}
			}
		}()
	})
}

// --- HTTP handlers (admin only via routeAllowed on /api/v1/admin/*) ---

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	list, err := s.listBackups()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// The page renders every row; keep the response bounded even if retention
	// was misconfigured (download/restore look up against the full list).
	const maxBackupListResponse = 500
	if len(list) > maxBackupListResponse {
		list = list[:maxBackupListResponse]
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	meta, err := s.createPGBackup(s.actorName(r), "manual")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "info", Actor: s.actorName(r), IP: s.clientIP(r), Message: "创建 PostgreSQL 备份：" + meta.ID})
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	list, err := s.listBackups()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	for _, m := range list {
		if m.ID != id {
			continue
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+m.ID+"\"")
		http.ServeFile(w, r, m.Path)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "备份不存在"})
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Confirm string `json:"confirm"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Confirm != "RESTORE" && in.Confirm != id {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请在 confirm 字段填写 RESTORE 或备份 ID 以二次确认"})
		return
	}
	if err := s.restorePGBackup(id, s.actorName(r)); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hint": "还原已执行（删库重建模式，还原前已自动创建保护性备份）。PG 周期刷写已暂停，请立即重启服务端进程以重新加载内存状态并恢复刷写"})
}

func (s *Server) handleGetRetention(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Retention())
}

func (s *Server) handleSetRetention(w http.ResponseWriter, r *http.Request) {
	var in RetentionConfig
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if err := s.cfg.SetRetention(in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "retention": s.cfg.Retention()})
}

// maskedBackupCfg is the backup config as it may leave the server: the S3
// credentials are masked (SetBackupCfg keeps the stored value when a masked or
// blank one comes back).
func (s *Server) maskedBackupCfg() BackupConfig {
	b := s.cfg.BackupCfg()
	b.Remote.SecretKey = maskSecret(b.Remote.SecretKey)
	b.Remote.AccessKey = maskSecret(b.Remote.AccessKey)
	return b
}

func (s *Server) handleGetBackupCfg(w http.ResponseWriter, r *http.Request) {
	b := s.maskedBackupCfg()
	// include_vm / vm_days / include_recordings must round-trip: the settings page
	// posts the whole object back and SetBackupCfg replaces it wholesale, so a
	// missing field here silently switched both DR halves off on the next save.
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":            b.Enabled,
		"daily_at":           b.DailyAt,
		"retain_count":       b.RetainCount,
		"dir":                b.Dir,
		"remote":             b.Remote,
		"include_vm":         b.IncludeVM,
		"vm_days":            b.VMDays,
		"include_recordings": b.IncludeRecordings,
		"dir_effective":      backupDir(b),
		"tools":              backupToolsStatus(),
	})
}

const (
	maxBackupRetainCount = 1000
	maxBackupVMDays      = 3650
)

// normalizeBackupDailyAt parses a 24h H:MM / HH:MM time and returns it in the
// canonical "15:04" form the scheduler compares against. "" is valid (default).
func normalizeBackupDailyAt(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", true
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return "", false
	}
	return t.Format("15:04"), true
}

func (s *Server) handleSetBackupCfg(w http.ResponseWriter, r *http.Request) {
	var in BackupConfig
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// The scheduler matches time.Now().Format("15:04") by exact equality, so any
	// non-canonical value ("2:30", "02:30:00") meant backups silently never ran.
	daily, ok := normalizeBackupDailyAt(in.DailyAt)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "backup.daily_at_invalid", in.DailyAt)})
		return
	}
	in.DailyAt = daily
	if in.RetainCount > maxBackupRetainCount {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "backup.retain_count_invalid", maxBackupRetainCount)})
		return
	}
	if in.VMDays > maxBackupVMDays {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "backup.vm_days_invalid", maxBackupVMDays)})
		return
	}
	if err := s.cfg.SetBackupCfg(in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Same masking as GET: the stored secret is copied back in when the form
	// sends it blank, so echoing BackupCfg() leaked it on every save.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backup": s.maskedBackupCfg()})
}

func (s *Server) handleGetCmdPolicy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.CmdPolicy())
}

func (s *Server) handleSetCmdPolicy(w http.ResponseWriter, r *http.Request) {
	var in CmdPolicyConfig
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if err := s.cfg.SetCmdPolicy(in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cmd_policy": s.cfg.CmdPolicy()})
}
