package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// secretKeyStoreFile persists rotatable config-encryption keys so ops need not
// manually edit AIOPS_SECRET_KEYS_PREV after a rotation.
type secretKeyStoreFile struct {
	Current     secretKeyMaterial   `json:"current"`
	Previous    []secretKeyMaterial `json:"previous,omitempty"`
	RotatedAt   int64               `json:"rotated_at,omitempty"`
	IntervalDay int                 `json:"interval_days,omitempty"` // 0 = disabled auto
}

type secretKeyMaterial struct {
	ID         string `json:"id"`
	Passphrase string `json:"passphrase"`
}

var (
	secretStoreMu   sync.Mutex
	secretStoreOnce sync.Once

	// secretKeyStoreDirMu guards secretKeyStoreDir, the directory of the server
	// config file (set by main before anything touches the key store).
	secretKeyStoreDirMu sync.RWMutex
	secretKeyStoreDir   string
)

const secretKeyStoreFileName = "secret_keys.json"

// setSecretKeyStoreDir makes the key store default to the config file's
// directory — in the official image that is the /app/data volume.
func setSecretKeyStoreDir(dir string) {
	secretKeyStoreDirMu.Lock()
	secretKeyStoreDir = strings.TrimSpace(dir)
	secretKeyStoreDirMu.Unlock()
}

// secretKeyStorePath resolves where rotatable keys are persisted:
//
//  1. AIOPS_SECRET_KEY_STORE (explicit file), then AIOPS_DATA_DIR/secret_keys.json;
//  2. next to the config file (persistent volume in Docker);
//  3. the legacy ./secret_keys.json, but only when it already exists and the
//     config-dir store does not (bare-metal installs that started in another cwd).
//
// The old default was always ./secret_keys.json, i.e. /app in the official
// image — the container's writable layer. A rotated key there vanished on the
// next container recreation and took every encrypted config secret with it.
func secretKeyStorePath() string {
	if p := strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEY_STORE")); p != "" {
		return p
	}
	if d := strings.TrimSpace(os.Getenv("AIOPS_DATA_DIR")); d != "" {
		return filepath.Join(d, secretKeyStoreFileName)
	}
	legacy := filepath.Join(".", secretKeyStoreFileName)
	secretKeyStoreDirMu.RLock()
	dir := secretKeyStoreDir
	secretKeyStoreDirMu.RUnlock()
	if dir == "" {
		return legacy
	}
	p := filepath.Join(dir, secretKeyStoreFileName)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return p
}

func loadSecretKeyStore() (secretKeyStoreFile, error) {
	var st secretKeyStoreFile
	b, err := os.ReadFile(secretKeyStorePath())
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, err
	}
	return st, nil
}

func saveSecretKeyStore(st secretKeyStoreFile) error {
	path := secretKeyStorePath()
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	// tmp + fsync + rename: the store is the only copy of a rotated key, so a
	// crash mid-write must never leave it truncated.
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// applySecretKeyStoreToEnv injects store keys into process env for loadAllSecretKeys.
func applySecretKeyStoreToEnv(st secretKeyStoreFile) {
	if strings.TrimSpace(st.Current.Passphrase) == "" {
		return
	}
	_ = os.Setenv("AIOPS_SECRET_KEY", st.Current.Passphrase)
	if st.Current.ID != "" {
		_ = os.Setenv("AIOPS_SECRET_KEY_ID", st.Current.ID)
	}
	var parts []string
	for _, p := range st.Previous {
		if p.ID == "" || p.Passphrase == "" {
			continue
		}
		parts = append(parts, p.ID+":"+p.Passphrase)
	}
	if len(parts) > 0 {
		_ = os.Setenv("AIOPS_SECRET_KEYS_PREV", strings.Join(parts, ","))
	}
}

func initSecretKeyStoreFromEnv() {
	secretStoreOnce.Do(func() {
		st, err := loadSecretKeyStore()
		if err == nil && st.Current.Passphrase != "" {
			// The store wins over the environment (it holds rotated keys). Say so
			// loudly when the env key is not in it: an operator who changed
			// AIOPS_SECRET_KEY expecting it to take effect would otherwise be
			// surprised, and a store from another deployment would decrypt nothing.
			if envKey := strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEY")); envKey != "" && !secretKeyStoreHasPassphrase(st, envKey) {
				slog.Warn("AIOPS_SECRET_KEY 与密钥库中的任何密钥都不一致：以密钥库为准（如需改用环境变量中的密钥，请先确认其可解密现有配置）",
					"store", secretKeyStorePath(), "store_primary_id", st.Current.ID)
			}
			applySecretKeyStoreToEnv(st)
			slog.Info("已从密钥库加载配置加密密钥", "primary_id", st.Current.ID, "prev", len(st.Previous), "store", secretKeyStorePath())
			return
		}
		// Seed store from env if present so future rotations have a file baseline.
		cur := strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEY"))
		if cur == "" {
			return
		}
		// Auto-rotation stays OFF unless an operator turns it on (rotation via the
		// API/UI sets interval_days explicitly). Seeding 90 days meant a silent
		// re-encryption under a random key no one had written down.
		st = secretKeyStoreFile{
			Current:   secretKeyMaterial{ID: currentSecretKeyID(), Passphrase: cur},
			Previous:  secretKeysPrevFromEnv(),
			RotatedAt: time.Now().Unix(),
		}
		if err := saveSecretKeyStore(st); err != nil {
			slog.Warn("初始化密钥库失败", "err", err)
		}
	})
}

// secretKeysPrevFromEnv parses AIOPS_SECRET_KEYS_PREV ("id:pass,id:pass").
func secretKeysPrevFromEnv() []secretKeyMaterial {
	var out []secretKeyMaterial
	prev := strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEYS_PREV"))
	if prev == "" {
		return nil
	}
	for _, part := range strings.Split(prev, ",") {
		part = strings.TrimSpace(part)
		idx := strings.IndexByte(part, ':')
		if idx <= 0 || idx >= len(part)-1 {
			continue
		}
		out = append(out, secretKeyMaterial{ID: strings.TrimSpace(part[:idx]), Passphrase: part[idx+1:]})
	}
	return out
}

func secretKeyStoreHasPassphrase(st secretKeyStoreFile, pass string) bool {
	if st.Current.Passphrase == pass {
		return true
	}
	for _, p := range st.Previous {
		if p.Passphrase == pass {
			return true
		}
	}
	return false
}

// newSecretKeyID returns a key id not used by the store's current or previous
// keys. Ids used to be "v<date>" with a suffix only on a clash with Current, so a
// third rotation on one day reused an id still in Previous — and
// loadAllSecretKeys skips duplicate ids, silently dropping that older key.
func newSecretKeyID(st secretKeyStoreFile) string {
	used := map[string]bool{st.Current.ID: true}
	for _, p := range st.Previous {
		used[p.ID] = true
	}
	base := "v" + time.Now().UTC().Format("20060102")
	if !used[base] {
		return base
	}
	for i := 0; i < 64; i++ {
		b := make([]byte, 3)
		if _, err := rand.Read(b); err != nil {
			break
		}
		if id := base + "-" + hex.EncodeToString(b); !used[id] {
			return id
		}
	}
	return fmt.Sprintf("%s-%d", base, time.Now().UnixNano())
}

func generateSecretPassphrase() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// rotateConfigSecretKey generates a new primary key, keeps previous for decrypt,
// applies env, and re-saves config so ciphertext migrates to enc:v2:<new_kid>:…
func (s *Server) rotateConfigSecretKey(actor string, intervalDays int) (map[string]any, error) {
	secretStoreMu.Lock()
	defer secretStoreMu.Unlock()
	initSecretKeyStoreFromEnv()

	st, err := loadSecretKeyStore()
	if err != nil || st.Current.Passphrase == "" {
		cur := strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEY"))
		if cur == "" {
			return nil, fmt.Errorf("未配置 AIOPS_SECRET_KEY / 密钥库，无法轮换")
		}
		st = secretKeyStoreFile{
			Current:  secretKeyMaterial{ID: currentSecretKeyID(), Passphrase: cur},
			Previous: secretKeysPrevFromEnv(),
		}
	}
	if intervalDays > 0 {
		st.IntervalDay = intervalDays
	}
	pass, err := generateSecretPassphrase()
	if err != nil {
		return nil, err
	}
	newID := newSecretKeyID(st)
	if st.Current.Passphrase != "" {
		st.Previous = append([]secretKeyMaterial{st.Current}, st.Previous...)
	}
	st.Current = secretKeyMaterial{ID: newID, Passphrase: pass}
	st.RotatedAt = time.Now().Unix()
	// Persist the new key BEFORE anything encrypts with it. The old order switched
	// the process env first, so a failed store write left the server sealing every
	// later save under a key that existed nowhere on disk.
	if err := saveSecretKeyStore(st); err != nil {
		return nil, fmt.Errorf("写入密钥库失败（未轮换）: %w", err)
	}
	applySecretKeyStoreToEnv(st)
	// Values kept encrypted in memory (CI/CD tokens) are not re-sealed by save();
	// re-wrap them under the new primary key, then rewrite the whole config.
	rewrapped := s.cfg.rewrapStoredCiphertext()
	if err := s.cfg.save(); err != nil {
		// The new key is already persisted and the old one is still in Previous,
		// so the stored config stays decryptable; keep every previous key.
		return nil, fmt.Errorf("轮换后重加密配置失败: %w", err)
	}
	// Only now that nothing persisted references the oldest keys may they be
	// dropped from the store.
	if len(st.Previous) > 5 {
		st.Previous = st.Previous[:5]
		if err := saveSecretKeyStore(st); err != nil {
			slog.Warn("裁剪历史密钥失败（不影响解密）", "err", err)
		} else {
			applySecretKeyStoreToEnv(st)
		}
	}
	slog.Info("配置加密密钥已轮换", "actor", actor, "primary_id", newID, "prev", len(st.Previous), "rewrapped", rewrapped)
	return map[string]any{
		"ok": true, "primary_id": newID, "previous_count": len(st.Previous),
		"rotated_at": st.RotatedAt, "interval_days": st.IntervalDay,
		"store": secretKeyStorePath(), "keys": secretKeyStatus(),
	}, nil
}

func (s *Server) handleRotateSecretKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Confirm      string `json:"confirm"`
		IntervalDays int    `json:"interval_days"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Confirm != "ROTATE" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请在 confirm 字段填写 ROTATE"})
		return
	}
	out, err := s.rotateConfigSecretKey(s.actorName(r), in.IntervalDays)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.store.AddLog(LogEntry{
		Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r),
		Message: fmt.Sprintf("轮换配置加密密钥 → %v", out["primary_id"]),
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSecretRotateStatus(w http.ResponseWriter, r *http.Request) {
	initSecretKeyStoreFromEnv()
	st, err := loadSecretKeyStore()
	out := secretKeyStatus()
	out["store_path"] = secretKeyStorePath()
	if err == nil {
		out["rotated_at"] = st.RotatedAt
		out["interval_days"] = st.IntervalDay
		out["store_loaded"] = st.Current.Passphrase != ""
	} else {
		out["store_loaded"] = false
	}
	writeJSON(w, http.StatusOK, out)
}

// rewrapStoredCiphertext re-seals, under the current primary key, the config
// values that are kept ENCRYPTED in memory and therefore not re-encrypted by
// save() (encryptConfigSecrets passes ciphertext through): today the CI/CD
// connection tokens. Without this, tokens stayed sealed under whatever key was
// primary when they were saved and became unrecoverable once rotation pushed
// that key out of the previous-keys window. Undecryptable values are left
// untouched. Returns how many values changed; the caller persists via save().
func (cs *ConfigStore) rewrapStoredCiphertext() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.cfg.CICDConnections) == 0 {
		return 0
	}
	conns := append([]CICDConnection(nil), cs.cfg.CICDConnections...) // copy-on-write: snapshots may share the old slice
	primaryPrefix := ""
	if keys := loadAllSecretKeys(); len(keys) > 0 {
		primaryPrefix = secretEncPrefixV2 + keys[0].ID + ":"
	}
	n := 0
	for i := range conns {
		tok := conns[i].Token
		if tok == "" || (primaryPrefix != "" && strings.HasPrefix(tok, primaryPrefix)) {
			continue
		}
		plain, ok := decryptSecretOK(tok)
		if !ok || plain == "" {
			continue
		}
		if nt := encryptSecret(plain); nt != "" && nt != tok {
			conns[i].Token = nt
			n++
		}
	}
	if n > 0 {
		cs.cfg.CICDConnections = conns
	}
	return n
}

var secretRotateOnce sync.Once

func (s *Server) startSecretRotateScheduler() {
	secretRotateOnce.Do(func() {
		go func() {
			initSecretKeyStoreFromEnv()
			t := time.NewTicker(6 * time.Hour)
			defer t.Stop()
			for range t.C {
				st, err := loadSecretKeyStore()
				if err != nil || st.IntervalDay <= 0 || st.Current.Passphrase == "" {
					continue
				}
				due := st.RotatedAt + int64(st.IntervalDay)*86400
				if time.Now().Unix() < due {
					continue
				}
				if _, err := s.rotateConfigSecretKey("scheduler", st.IntervalDay); err != nil {
					slog.Error("scheduled secret key rotation failed", "err", err)
				}
			}
		}()
	})
}
