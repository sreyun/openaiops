package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// LicenseHub (https://store.sreyun.com) Ed25519 商业授权校验与社区版能力收敛。
// 支持 3 段 prefixed-token（AIOPS-LIC1.<payload>.<sig>）与 2 段（<payload>.<sig>）。
// 缺省 / 过期 / 无效授权绝不锁死系统或删除数据，仅平滑回退至开源社区版。
// v1.21.0 加固：设备级 lhd_ 令牌、Ed25519 在线签名回执、多公钥/吊销感知、时钟回拨防线、负到期拦截与 0600 原子写入。

const (
	licenseProductCode   = "openaiops"
	licenseDefaultHubURL = "https://store.sreyun.com"
	licenseDefaultPubKey = "Z2jvrkn5D25niyt87++AvlVRv+VBCfacb3/EH20FE6A="
	licenseClockSkew     = 5 * time.Minute
	licenseMaxHops       = 4
)

type licensePublicKeyEntry struct {
	KID       string `json:"kid"`
	PublicKey string `json:"public_key"`
	Status    string `json:"status"` // active | verify_only | revoked
}

type licensePersistedState struct {
	HighWatermarkUnix int64                   `json:"high_watermark_unix,omitempty"`
	VerifyToken       string                  `json:"verify_token,omitempty"`
	CachedKeys        []licensePublicKeyEntry `json:"cached_keys,omitempty"`
	RevokedSerial     string                  `json:"revoked_serial,omitempty"`
	RevokedReason     string                  `json:"revoked_reason,omitempty"`
	LastVerifiedAt    int64                   `json:"last_verified_at,omitempty"`
}

// enforceLicenseInTest 仅在 license_hub_test.go 中置为 true，避免影响既有功能单测。
var enforceLicenseInTest bool

type licenseLimits struct {
	MaxHosts       int  `json:"max_hosts"` // 0 = 不限
	AllowAI        bool `json:"allow_ai"`
	AllowPlaybook  bool `json:"allow_playbook"`
	AllowMobileApp bool `json:"allow_mobile_app"`
}

var (
	communityLicenseLimits = licenseLimits{
		MaxHosts:       5,
		AllowAI:        false,
		AllowPlaybook:  false,
		AllowMobileApp: false,
	}
	proLicenseLimits = licenseLimits{
		MaxHosts:       50,
		AllowAI:        true,
		AllowPlaybook:  true,
		AllowMobileApp: true,
	}
	enterpriseLicenseLimits = licenseLimits{
		MaxHosts:       0,
		AllowAI:        true,
		AllowPlaybook:  true,
		AllowMobileApp: true,
	}
)

type licenseClaims struct {
	ID          string          `json:"id,omitempty"`
	Customer    string          `json:"customer"`
	Product     string          `json:"product,omitempty"`
	Serial      string          `json:"serial,omitempty"`
	KeyID       string          `json:"kid,omitempty"`
	Edition     string          `json:"edition,omitempty"`
	Plan        string          `json:"plan,omitempty"`
	Alg         string          `json:"alg,omitempty"`
	InstallID   string          `json:"install_id,omitempty"`
	MachineCode string          `json:"machine_code,omitempty"`
	MaxHosts    int             `json:"max_hosts,omitempty"`
	IssuedAt    int64           `json:"issued_at,omitempty"`
	ExpiresAt   json.RawMessage `json:"expires_at,omitempty"`
	Expires     string          `json:"expires,omitempty"`
	GraceDays   int             `json:"grace_days,omitempty"`
	CheckAfter  int64           `json:"check_after,omitempty"`
	Perpetual   bool            `json:"perpetual,omitempty"`
	Limits      map[string]int  `json:"limits,omitempty"`
}

type licenseStatus struct {
	Edition        string        `json:"edition"`
	State          string        `json:"state"`
	Reason         string        `json:"reason,omitempty"`
	Serial         string        `json:"serial,omitempty"`
	Customer       string        `json:"customer,omitempty"`
	ExpiresAt      string        `json:"expires_at,omitempty"`
	Perpetual      bool          `json:"perpetual,omitempty"`
	Limits         licenseLimits `json:"limits"`
	MachineCode    string        `json:"machine_code"`
	BuyURL         string        `json:"buy_url"`
	UpgradePath    string        `json:"upgrade_path"`
	ClockTampered  bool          `json:"clock_tampered,omitempty"`
	HasDeviceToken bool          `json:"has_device_token,omitempty"`
}

func licenseHubURL() string {
	v := strings.TrimSpace(os.Getenv("AIOPS_LICENSEHUB_URL"))
	if v == "" {
		return licenseDefaultHubURL
	}
	if strings.EqualFold(v, "off") {
		return ""
	}
	return strings.TrimRight(v, "/")
}

func licenseTrustedKeys() []ed25519.PublicKey {
	raw := strings.TrimSpace(os.Getenv("AIOPS_LICENSE_PUBLIC_KEY"))
	list := []string{licenseDefaultPubKey}
	if raw != "" {
		list = strings.Split(raw, ",")
	}
	var out []ed25519.PublicKey
	for _, s := range list {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err == nil && len(b) == ed25519.PublicKeySize {
			out = append(out, ed25519.PublicKey(b))
		}
	}
	return out
}

func licenseMachineCode(seed string) string {
	sum := sha256.Sum256([]byte(licenseProductCode + "|" + seed))
	return "MC-" + strings.ToUpper(hex.EncodeToString(sum[:12]))
}

func parseLicenseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return t.Add(23*time.Hour + 59*time.Minute + 59*time.Second), true
		}
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func parseLicenseTimeRaw(raw json.RawMessage, fallback string) (time.Time, bool, bool) {
	if len(raw) > 0 {
		var unix int64
		if json.Unmarshal(raw, &unix) == nil {
			if unix < 0 {
				return time.Time{}, false, true
			}
			if unix > 0 {
				return time.Unix(unix, 0).UTC(), true, false
			}
			return time.Time{}, false, false
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if t, ok := parseLicenseTime(s); ok {
				return t, true, false
			}
		}
	}
	t, ok := parseLicenseTime(fallback)
	return t, ok, false
}

func licenseNormalizeMC(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func verifyHubLicenseToken(keys []ed25519.PublicKey, token string, now time.Time) licenseStatus {
	return verifyHubLicenseTokenWithOptions(keys, nil, token, "", now, 0)
}

func verifyHubLicenseTokenWithOptions(keys []ed25519.PublicKey, entries []licensePublicKeyEntry, token, machineCode string, now time.Time, hwmUnix int64) licenseStatus {
	buyBase := licenseHubURL()
	if buyBase == "" {
		buyBase = licenseDefaultHubURL
	}
	base := licenseStatus{
		Edition:     "community",
		State:       "unlicensed",
		Limits:      communityLicenseLimits,
		BuyURL:      buyBase + "/portal/products/" + licenseProductCode,
		UpgradePath: "/upgrade",
	}
	clean := strings.Join(strings.Fields(token), "")
	if clean == "" {
		return base
	}
	parts := strings.Split(clean, ".")
	if len(parts) == 3 && strings.Contains(strings.ToUpper(parts[0]), "-LIC") {
		parts = parts[1:]
	}
	if len(parts) != 2 {
		base.State, base.Reason = "invalid", "License 格式无效"
		return base
	}
	payloadStr, sigStr := parts[0], parts[1]
	body, err1 := base64.RawURLEncoding.DecodeString(payloadStr)
	sig, err2 := base64.RawURLEncoding.DecodeString(sigStr)
	if err1 != nil || err2 != nil || len(sig) != ed25519.SignatureSize {
		base.State, base.Reason = "invalid", "License 签名或编码无效"
		return base
	}
	var c licenseClaims
	if json.Unmarshal(body, &c) != nil {
		base.State, base.Reason = "invalid", "License JSON 解析失败"
		return base
	}
	if c.Alg != "" && !strings.EqualFold(c.Alg, "ed25519") {
		base.State, base.Reason = "invalid", "不支持的签名算法："+c.Alg
		return base
	}
	verified := false
	if kid := strings.TrimSpace(c.KeyID); kid != "" && len(entries) > 0 {
		for _, e := range entries {
			if strings.TrimSpace(e.KID) != kid {
				continue
			}
			if strings.TrimSpace(e.Status) == "revoked" {
				base.State, base.Reason = "invalid", "签发该 License 的密钥已被吊销，请重新获取有效 License"
				return base
			}
			pub, perr := base64.StdEncoding.DecodeString(strings.TrimSpace(e.PublicKey))
			if perr == nil && len(pub) == ed25519.PublicKeySize && (ed25519.Verify(pub, body, sig) || ed25519.Verify(pub, []byte(payloadStr), sig)) {
				verified = true
				break
			}
			base.State, base.Reason = "invalid", "签名无效或不是思锐云官方公钥签发的 License"
			return base
		}
	}
	if !verified {
		for _, k := range keys {
			if ed25519.Verify(k, body, sig) || ed25519.Verify(k, []byte(payloadStr), sig) {
				verified = true
				break
			}
		}
	}
	if !verified {
		for _, e := range entries {
			if strings.TrimSpace(e.Status) == "revoked" {
				continue
			}
			pub, perr := base64.StdEncoding.DecodeString(strings.TrimSpace(e.PublicKey))
			if perr == nil && len(pub) == ed25519.PublicKeySize && (ed25519.Verify(pub, body, sig) || ed25519.Verify(pub, []byte(payloadStr), sig)) {
				verified = true
				break
			}
		}
	}
	if !verified {
		base.State, base.Reason = "invalid", "签名无效或不是思锐云官方公钥签发的 License"
		return base
	}
	if c.Product != "" && !strings.EqualFold(c.Product, licenseProductCode) {
		base.State, base.Reason = "invalid", "该 License 属于其他产品（"+c.Product+"）"
		return base
	}
	boundMC := strings.TrimSpace(c.InstallID)
	if boundMC == "" {
		boundMC = strings.TrimSpace(c.MachineCode)
	}
	if boundMC != "" && strings.TrimSpace(machineCode) != "" && licenseNormalizeMC(boundMC) != licenseNormalizeMC(machineCode) {
		base.State, base.Reason = "invalid", "该 License 绑定的机器码与本机不一致"
		return base
	}
	if (hwmUnix > 0 && now.Unix()+int64(licenseClockSkew.Seconds()) < hwmUnix) ||
		(c.IssuedAt > 0 && c.IssuedAt > now.Unix()+int64(licenseClockSkew.Seconds())) {
		base.State = "clock_tampered"
		base.ClockTampered = true
		base.Reason = "检测到系统时钟异常回拨或偏移，已平滑回退至开源社区版，请校准服务器时间"
		return base
	}
	rawEd := strings.ToLower(strings.TrimSpace(c.Edition))
	if rawEd == "" {
		rawEd = strings.ToLower(strings.TrimSpace(c.Plan))
	}
	edition := "pro"
	limits := proLicenseLimits
	switch {
	case strings.HasPrefix(rawEd, "enterprise"):
		edition, limits = "enterprise", enterpriseLicenseLimits
	case strings.HasPrefix(rawEd, "community") || strings.HasPrefix(rawEd, "free"):
		edition, limits = "community", communityLicenseLimits
	default:
		if v := c.Limits["hosts"]; v > 0 {
			limits.MaxHosts = v
		} else if v := c.Limits["max_hosts"]; v > 0 {
			limits.MaxHosts = v
		}
	}

	if c.Serial == "" {
		c.Serial = c.ID
	}
	if c.MaxHosts > 0 && edition == "pro" {
		limits.MaxHosts = c.MaxHosts
	}
	base.Serial = c.Serial
	base.Customer = c.Customer

	exp, hasExp, negExp := parseLicenseTimeRaw(c.ExpiresAt, c.Expires)
	if negExp {
		base.State, base.Reason = "invalid", "License 到期时间字段无效"
		return base
	}
	perpetual := c.Perpetual || !hasExp
	base.Perpetual = perpetual

	if !perpetual && hasExp {
		base.ExpiresAt = exp.Format(time.RFC3339)
		grace := c.GraceDays
		if grace <= 0 {
			grace = 7
		}
		graceUntil := exp.Add(time.Duration(grace) * 24 * time.Hour)
		if now.After(graceUntil) {
			base.Edition = "community"
			base.State = "expired"
			base.Reason = fmt.Sprintf("License 已于 %s 到期，已平滑回退至开源社区版", exp.Format("2006-01-02"))
			base.Limits = communityLicenseLimits
			return base
		}
		if now.After(exp) {
			base.Edition = edition
			base.State = "grace"
			base.Reason = fmt.Sprintf("License 已到期，当前处于 %d 天宽限期，请及时续费", grace)
			base.Limits = limits
			return base
		}
	}
	base.Edition = edition
	base.State = "valid"
	base.Limits = limits
	return base
}

func licenseStatePath(licPath string) string { return licPath + ".state.json" }

func readLicenseState(licPath string) licensePersistedState {
	var ps licensePersistedState
	if b, err := os.ReadFile(licenseStatePath(licPath)); err == nil {
		_ = json.Unmarshal(b, &ps)
	}
	return ps
}

func atomicWriteLicenseFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lic-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(path)
		if err2 := os.Rename(tmpName, path); err2 != nil {
			return err
		}
	}
	cleanup = false
	return nil
}

func saveLicenseState(licPath string, ps licensePersistedState) {
	if b, err := json.MarshalIndent(ps, "", "  "); err == nil {
		_ = atomicWriteLicenseFile(licenseStatePath(licPath), b)
	}
}

func (s *Server) licenseFilePath() string {
	dir := ""
	if s.cfg != nil {
		dir = s.cfg.securityDataDir()
	}
	if dir == "" {
		dir = "./data"
	}
	return filepath.Join(dir, ".license")
}

func (s *Server) currentLicenseStatus() licenseStatus {
	mc := licenseMachineCode(s.licenseFilePath())
	if (testing.Testing() && !enforceLicenseInTest) || strings.TrimSpace(os.Getenv("AIOPS_DEMO_USER")) != "" {
		return licenseStatus{
			Edition:     "pro",
			State:       "demo",
			Reason:      "演示/测试模式已开放全部 Pro 能力",
			Limits:      enterpriseLicenseLimits,
			MachineCode: mc,
			BuyURL:      licenseDefaultHubURL + "/portal/products/" + licenseProductCode,
			UpgradePath: "/upgrade",
		}
	}
	tok := strings.TrimSpace(os.Getenv("AIOPS_LICENSE"))
	if tok == "" {
		if f := strings.TrimSpace(os.Getenv("AIOPS_LICENSE_FILE")); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				tok = strings.TrimSpace(string(b))
			}
		}
	}
	if tok == "" {
		if b, err := os.ReadFile(s.licenseFilePath()); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}
	p := s.licenseFilePath()
	ps := readLicenseState(p)
	now := time.Now()
	if now.Unix() > ps.HighWatermarkUnix {
		ps.HighWatermarkUnix = now.Unix()
		saveLicenseState(p, ps)
	}
	st := verifyHubLicenseTokenWithOptions(licenseTrustedKeys(), ps.CachedKeys, tok, mc, now, ps.HighWatermarkUnix)
	if ps.RevokedSerial != "" && strings.EqualFold(ps.RevokedSerial, strings.TrimSpace(st.Serial)) {
		st.Edition = "community"
		st.State = "revoked"
		st.Limits = communityLicenseLimits
		st.Reason = ps.RevokedReason
		if st.Reason == "" {
			st.Reason = "License 已在思锐云授权中心吊销或解绑"
		}
	}
	st.MachineCode = mc
	st.HasDeviceToken = ps.VerifyToken != ""
	return st
}

func (s *Server) requirePro(feature string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := s.currentLicenseStatus()
		if st.Edition == "community" {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error":        fmt.Sprintf("%s属于 openaiops Pro 商业版能力（¥59.9/月 或 ¥599/年，免登录直达微信/支付宝），请前往本机 /upgrade 一键订阅并激活", feature),
				"code":         "pro_required",
				"buy_url":      st.BuyURL,
				"upgrade_path": "/upgrade",
				"edition":      st.Edition,
			})
			return
		}
		next(w, r)
	}
}

func sanitizeLicenseStatusForAPI(st licenseStatus) licenseStatus {
	if st.Edition != "community" || st.Serial != "" || strings.Contains(st.Customer, "@") {
		st.Customer = ""
	}
	if st.Edition != "community" && (st.State == "valid" || st.State == "grace") {
		st.BuyURL = ""
	}
	return st
}

func (s *Server) handleGetAdminLicense(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, sanitizeLicenseStatusForAPI(s.currentLicenseStatus()))
}

func (s *Server) handleSetAdminLicense(w http.ResponseWriter, r *http.Request) {
	var body struct {
		License string `json:"license"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	tok := strings.TrimSpace(body.License)
	if tok == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请上传 .lic 授权文件或粘贴 License 内容"})
		return
	}
	p := s.licenseFilePath()
	ps := readLicenseState(p)
	now := time.Now()
	st := verifyHubLicenseTokenWithOptions(licenseTrustedKeys(), ps.CachedKeys, tok, licenseMachineCode(p), now, ps.HighWatermarkUnix)
	if st.State != "valid" && st.State != "grace" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": st.Reason})
		return
	}
	if err := atomicWriteLicenseFile(p, []byte(tok+"\n")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存 License 失败"})
		return
	}
	ps.RevokedSerial = ""
	ps.RevokedReason = ""
	if now.Unix() > ps.HighWatermarkUnix {
		ps.HighWatermarkUnix = now.Unix()
	}
	saveLicenseState(p, ps)
	writeJSON(w, http.StatusOK, sanitizeLicenseStatusForAPI(s.currentLicenseStatus()))
}

func (s *Server) handleDeleteAdminLicense(w http.ResponseWriter, r *http.Request) {
	p := s.licenseFilePath()
	st := s.currentLicenseStatus()
	ps := readLicenseState(p)
	if base := licenseHubURL(); base != "" && ps.VerifyToken != "" && st.Serial != "" {
		cctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		_ = deactivateHubOnline(cctx, base, ps.VerifyToken, st.Serial, st.MachineCode)
		cancel()
	}
	_ = os.Remove(p)
	ps.VerifyToken = ""
	ps.RevokedSerial = ""
	ps.RevokedReason = ""
	saveLicenseState(p, ps)
	writeJSON(w, http.StatusOK, s.currentLicenseStatus())
}

func (s *Server) handleActivateAdminLicense(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email          string `json:"email"`
		Password       string `json:"password"`
		TOTP           string `json:"totp"`
		ActivationCode string `json:"activation_code"`
		CodeAlt        string `json:"activationCode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	code := strings.TrimSpace(body.ActivationCode)
	if code == "" {
		code = strings.TrimSpace(body.CodeAlt)
	}
	if code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请输入 20 位激活码"})
		return
	}
	base := licenseHubURL()
	if base == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前实例已关闭在线激活，请使用内网离线 .lic 导入"})
		return
	}
	email := strings.TrimSpace(body.Email)
	var (
		tok         string
		verifyToken string
		err         error
	)
	mc := licenseMachineCode(s.licenseFilePath())
	if email == "" && body.Password == "" {
		tok, verifyToken, err = activateHubByCodeWithToken(r.Context(), base, code, mc)
	} else {
		if email == "" || body.Password == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "使用账号密码模式时，请同时填写思锐云商城邮箱与密码"})
			return
		}
		tok, verifyToken, err = activateHubOnlineWithToken(r.Context(), base, email, body.Password, strings.TrimSpace(body.TOTP), code, mc)
	}
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	p := s.licenseFilePath()
	ps := readLicenseState(p)
	now := time.Now()
	st := verifyHubLicenseTokenWithOptions(licenseTrustedKeys(), ps.CachedKeys, tok, mc, now, ps.HighWatermarkUnix)
	if st.State != "valid" && st.State != "grace" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": st.Reason})
		return
	}
	if err := atomicWriteLicenseFile(p, []byte(tok+"\n")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存 License 失败"})
		return
	}
	if verifyToken != "" {
		ps.VerifyToken = verifyToken
	}
	ps.RevokedSerial = ""
	ps.RevokedReason = ""
	if now.Unix() > ps.HighWatermarkUnix {
		ps.HighWatermarkUnix = now.Unix()
	}
	saveLicenseState(p, ps)
	writeJSON(w, http.StatusOK, sanitizeLicenseStatusForAPI(s.currentLicenseStatus()))
}

func licenseHubHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func licenseRandomNonce() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func doHubJSON(ctx context.Context, method, baseURL, path, bearer string, in, out any) error {
	hc := licenseHubHTTPClient()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(baseURL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", licenseProductCode+"-licclient/3")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error.Message != "" {
			return errors.New(e.Error.Message)
		}
		return fmt.Errorf("思锐云授权服务请求失败（HTTP %d）", res.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func postHubJSON(ctx context.Context, baseURL, path, bearer string, in, out any) error {
	return doHubJSON(ctx, http.MethodPost, baseURL, path, bearer, in, out)
}

func fetchHubPublicKeys(ctx context.Context, baseURL string) ([]licensePublicKeyEntry, error) {
	var out []licensePublicKeyEntry
	return out, doHubJSON(ctx, http.MethodGet, baseURL, "/api/v1/products/"+licenseProductCode+"/public-keys", "", nil, &out)
}

func activateHubByCodeWithToken(ctx context.Context, baseURL, code, machineCode string) (string, string, error) {
	host, _ := os.Hostname()
	if host == "" {
		host = "openaiops"
	}
	var actOut struct {
		File        string `json:"file"`
		VerifyToken string `json:"verify_token"`
	}
	if err := postHubJSON(ctx, baseURL, "/api/v1/client/activate-code", "", map[string]string{
		"product":         licenseProductCode,
		"activation_code": code,
		"machine_code":    machineCode,
		"machine_name":    host,
	}, &actOut); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(actOut.File) == "" {
		return "", "", errors.New("思锐云商店未返回有效的 License 文件")
	}
	return actOut.File, strings.TrimSpace(actOut.VerifyToken), nil
}

func activateHubByCode(ctx context.Context, baseURL, code, machineCode string) (string, error) {
	f, _, err := activateHubByCodeWithToken(ctx, baseURL, code, machineCode)
	return f, err
}

func activateHubOnlineWithToken(ctx context.Context, baseURL, email, password, totp, code, machineCode string) (string, string, error) {
	var loginOut struct {
		Token string `json:"token"`
	}
	if err := postHubJSON(ctx, baseURL, "/api/v1/client/login", "", map[string]string{
		"email": email, "password": password, "totp_code": totp, "label": "openaiops",
	}, &loginOut); err != nil {
		return "", "", err
	}
	var actOut struct {
		File        string `json:"file"`
		VerifyToken string `json:"verify_token"`
	}
	if err := postHubJSON(ctx, baseURL, "/api/v1/client/activate", loginOut.Token, map[string]string{
		"product": licenseProductCode, "activation_code": code, "machine_code": machineCode, "machine_name": "openaiops",
	}, &actOut); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(actOut.File) == "" {
		return "", "", errors.New("思锐云商店未返回有效的 License 文件")
	}
	vt := strings.TrimSpace(actOut.VerifyToken)
	if vt == "" {
		vt = strings.TrimSpace(loginOut.Token)
	}
	return actOut.File, vt, nil
}

func activateHubOnline(ctx context.Context, baseURL, email, password, totp, code, machineCode string) (string, error) {
	f, _, err := activateHubOnlineWithToken(ctx, baseURL, email, password, totp, code, machineCode)
	return f, err
}

type hubVerifyResult struct {
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	ReplacedBy string `json:"replaced_by,omitempty"`
	License    *struct {
		Serial string `json:"serial"`
		File   string `json:"file"`
	} `json:"license,omitempty"`
	ServerTime int64  `json:"server_time"`
	KeyID      string `json:"key_id,omitempty"`
	Nonce      string `json:"nonce,omitempty"`
	Proof      string `json:"proof,omitempty"`
}

func licenseVerifyReceiptMessage(serial, machineCode, status, replacedBy, nonce string, serverTime int64) []byte {
	return []byte("verify|v1|" + licenseProductCode + "|" +
		strings.ToUpper(strings.TrimSpace(serial)) + "|" +
		licenseNormalizeMC(machineCode) + "|" +
		status + "|" +
		strings.ToUpper(strings.TrimSpace(replacedBy)) + "|" +
		nonce + "|" +
		strconv.FormatInt(serverTime, 10))
}

func verifyHubReceipt(keys []ed25519.PublicKey, entries []licensePublicKeyEntry, serial, machineCode, expectedNonce string, res *hubVerifyResult, now time.Time) error {
	if res == nil || strings.TrimSpace(res.Proof) == "" || res.ServerTime <= 0 || res.Nonce != expectedNonce {
		return errors.New("在线校验回执签名无效或已过期")
	}
	skew := now.Unix() - res.ServerTime
	if skew < 0 {
		skew = -skew
	}
	if time.Duration(skew)*time.Second > licenseClockSkew {
		return errors.New("在线校验回执时间戳偏差过大")
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(res.Proof))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("在线校验回执签名格式错误")
	}
	msg := licenseVerifyReceiptMessage(serial, machineCode, res.Status, res.ReplacedBy, expectedNonce, res.ServerTime)
	if kid := strings.TrimSpace(res.KeyID); kid != "" && len(entries) > 0 {
		for _, e := range entries {
			if strings.TrimSpace(e.KID) != kid {
				continue
			}
			if strings.TrimSpace(e.Status) == "revoked" {
				return errors.New("在线校验回执密钥已被吊销")
			}
			pub, perr := base64.StdEncoding.DecodeString(strings.TrimSpace(e.PublicKey))
			if perr == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, msg, sig) {
				return nil
			}
			return errors.New("在线校验回执验签失败")
		}
	}
	for _, k := range keys {
		if ed25519.Verify(k, msg, sig) {
			return nil
		}
	}
	for _, e := range entries {
		if strings.TrimSpace(e.Status) == "revoked" {
			continue
		}
		pub, perr := base64.StdEncoding.DecodeString(strings.TrimSpace(e.PublicKey))
		if perr == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, msg, sig) {
			return nil
		}
	}
	return errors.New("在线校验回执验签失败")
}

func verifyHubOnlineWithProof(ctx context.Context, baseURL, bearer, serial, machineCode string, keys []ed25519.PublicKey, entries []licensePublicKeyEntry, now time.Time) (*hubVerifyResult, error) {
	if strings.TrimSpace(bearer) == "" {
		return nil, errors.New("缺少设备验证令牌")
	}
	curSerial := strings.TrimSpace(serial)
	for hop := 0; hop < licenseMaxHops; hop++ {
		nonce := licenseRandomNonce()
		var out hubVerifyResult
		if err := postHubJSON(ctx, baseURL, "/api/v1/client/verify", bearer, map[string]string{
			"product":      licenseProductCode,
			"serial":       curSerial,
			"machine_code": machineCode,
			"nonce":        nonce,
		}, &out); err != nil {
			return nil, err
		}
		if err := verifyHubReceipt(keys, entries, curSerial, machineCode, nonce, &out, now); err != nil {
			return nil, err
		}
		if out.Status == "replaced" && strings.TrimSpace(out.ReplacedBy) != "" {
			curSerial = strings.TrimSpace(out.ReplacedBy)
			continue
		}
		return &out, nil
	}
	return nil, errors.New("授权替换链条过长")
}

func deactivateHubOnline(ctx context.Context, baseURL, bearer, serial, machineCode string) error {
	return postHubJSON(ctx, baseURL, "/api/v1/client/deactivate", bearer, map[string]string{
		"product":      licenseProductCode,
		"serial":       serial,
		"machine_code": machineCode,
	}, nil)
}

func (s *Server) handleUpgradePage(w http.ResponseWriter, r *http.Request) {
	st := s.currentLicenseStatus()
	hub := licenseHubURL()
	if hub == "" {
		hub = licenseDefaultHubURL
	}
	isActivated := st.Edition != "community" && (st.State == "valid" || st.State == "grace")
	edLabel := strings.ToUpper(st.Edition)
	switch strings.ToLower(st.Edition) {
	case "pro":
		edLabel = "Pro 专业版"
	case "enterprise":
		edLabel = "企业版"
	case "standard":
		edLabel = "标准版"
	}
	pillCls, pillText := "pill-comm", "开源社区版 · 免费"
	switch {
	case st.State == "demo":
		pillCls, pillText = "pill-demo", "演示模式 · Pro 能力已开放"
	case st.State == "grace":
		pillCls, pillText = "pill-warn", "已激活 · "+edLabel+"（宽限期内）"
	case isActivated:
		pillCls, pillText = "pill-ok", "已激活 · "+edLabel
	case st.State == "expired":
		pillCls, pillText = "pill-warn", "授权已过期 · 已平滑回退社区版"
	}

	hostQuota := "5 台"
	if st.Limits.MaxHosts == 0 {
		hostQuota = "不限"
	} else if st.Limits.MaxHosts > 0 {
		hostQuota = fmt.Sprintf("%d 台", st.Limits.MaxHosts)
	}
	boolText := func(b bool) string {
		if b {
			return "已解锁"
		}
		return "需 Pro 授权"
	}
	metaHTML := ""
	if st.Serial != "" || st.Perpetual || st.ExpiresAt != "" {
		expStr := "永久有效（买断版）"
		if !st.Perpetual && st.ExpiresAt != "" {
			expStr = st.ExpiresAt[:min(10, len(st.ExpiresAt))]
		}
		metaHTML = fmt.Sprintf(`<div class="hero-meta"><span>序列号 <strong>%s</strong></span><span>有效期 <strong>%s</strong></span><span>验签 <strong>✓ Ed25519 官方公钥</strong></span></div>`,
			html.EscapeString(orDash(st.Serial)), html.EscapeString(expStr))
	}
	reasonHTML := ""
	if st.Reason != "" && st.State != "demo" {
		reasonHTML = `<div class="hero-note">` + html.EscapeString(st.Reason) + `</div>`
	}
	removeBtnHTML := ""
	if st.Serial != "" || (st.Edition != "community" && st.State != "demo") {
		removeBtnHTML = `<button type="button" class="btn btn-danger-ghost" id="btnRemove">移除当前授权</button>`
	}
	topStoreBtn := ""
	heroTitle := "已激活 · " + edLabel
	heroSubtitle := "当前实例已完成正版商业授权激活。"
	plansBlock := ""
	dualOpen := `<details class="card" style="margin-top:16px"><summary style="cursor:pointer;font-weight:600;font-size:14px;color:var(--muted)">更换或重新导入授权</summary><div style="margin-top:16px">`
	dualClose := `</div></details>`
	trustBlock := ""
	legacyBlock := ""
	onlineCardTitle := "在线更换激活密钥"
	onlineCardDesc := "输入新的 20 位激活密钥即可在线校验并更换本机授权。"
	onlineCodeLabel := "新 20 位授权激活密钥"
	onlineBtnText := "✓ 验证并更换密钥"
	offlineCardTitle := "离线更换 .lic 授权文件"
	offlineCardDesc := "复制本机机器码，上传或粘贴新的离线 .lic 授权文件即可完成替换。"
	if !isActivated {
		onlineCardTitle = "在线一键激活"
		onlineCardDesc = "粘贴获取的 20 位激活码即可自动绑定本机并生效（无需额外密码）。"
		onlineCodeLabel = "20 位授权激活码"
		onlineBtnText = "⚡ 立即在线激活"
		offlineCardTitle = "离线 .lic 文件导入"
		offlineCardDesc = "纯内网环境请复制本机机器码，获取离线 .lic 授权文件后拖入下方即可生效。"
		legacyBlock = `<details class="legacy">
        <summary>旧版兼容：使用授权账号邮箱 + 密码激活</summary>
        <label class="lbl" for="actEmail">授权账号邮箱</label>
        <input id="actEmail" type="email" placeholder="name@company.com">
        <label class="lbl" for="actPwd">账号密码</label>
        <input id="actPwd" type="password" placeholder="输入登录密码（不落盘）">
        <label class="lbl" for="actTotp">两步验证码（未开启可留空）</label>
        <input id="actTotp" inputmode="numeric" maxlength="6" placeholder="6 位动态码（可选）">
      </details>`
		topStoreBtn = fmt.Sprintf(`<a class="btn btn-soft btn-sm" href="%s/portal/products/openaiops" target="_blank" rel="noopener">思锐云授权商城 ↗</a>`, hub)
		heroTitle = "openaiops 智能运维商业授权"
		heroSubtitle = "免登录直达微信 / 支付宝付款，付款后 3 秒认领获取 20 位激活码，或导出内网离线 .lic 授权文件。"
		dualOpen = `<div class="sec-head"><div><h2>激活本机授权</h2><p>支持外网 3 秒一键激活，也支持纯内网环境离线导入 .lic 授权文件（需以管理员身份登录本平台）。</p></div></div>`
		dualClose = ""
		plansBlock = fmt.Sprintf(`
  <div class="sec-head">
    <div><h2>选择版本并快速下单</h2><p>点击即可免登录直达微信 / 支付宝收银台，付款完成立即签发激活码与离线 .lic 文件。</p></div>
    <a class="btn btn-outline btn-sm" href="%s/portal/products/openaiops" target="_blank" rel="noopener">对比全部规格与企业定制 ↗</a>
  </div>
  <section class="plans">
    <div class="plan">
      <div class="plan-name">Pro 订阅版 · 月付</div>
      <div class="plan-sub">按月灵活订阅，随时可停，绝不自动扣款</div>
      <div class="price">¥59.9<small>/ 月</small></div>
      <ul class="feat">
        <li>纳管主机额度提升至 50 台</li>
        <li>解锁 AI 自动诊断与自动化编排剧本</li>
        <li>支持移动端 App 与在线 / 离线双模式激活</li>
      </ul>
      <a class="btn btn-outline btn-full" href="%s/portal/checkout?product=openaiops&amp;plan=pro-month&amp;currency=CNY" target="_blank" rel="noopener">⚡ 免登录直接支付</a>
    </div>
    <div class="plan rec">
      <span class="ribbon">推荐 · 省 2 个月</span>
      <div class="plan-name">Pro 订阅版 · 年付</div>
      <div class="plan-sub">立省 ¥119.8，支持开具企业增值税电子发票</div>
      <div class="price">¥599<small>/ 年</small></div>
      <ul class="feat">
        <li>纳管主机额度提升至 50 台</li>
        <li>全量解锁 AI 诊断、编排剧本与移动端 App</li>
        <li>AGPL-3.0 商业闭源使用豁免 + 7 天续费宽限</li>
      </ul>
      <a class="btn btn-primary btn-full" href="%s/portal/checkout?product=openaiops&amp;plan=pro-year&amp;currency=CNY" target="_blank" rel="noopener">⚡ 免登录直接支付</a>
    </div>
    <div class="plan">
      <div class="plan-name">Pro 专业版 · 永久买断</div>
      <div class="plan-sub">按 5 年订阅费一次性买断，含 12 个月原厂维护（企业定制版按需报价）</div>
      <div class="price">¥2,995<small>/ 买断</small></div>
      <ul class="feat">
        <li>不限期永久 Ed25519 商业授权，免 AGPL-3.0 传染</li>
        <li>支持至多 50 台主机，解锁 AI 诊断、编排剧本与移动端 App</li>
        <li>专为内网私有化部署打造，支持离线 .lic 断网稳定运行</li>
      </ul>
      <a class="btn btn-soft btn-full" href="%s/portal/checkout?product=openaiops&amp;plan=pro-perpetual&amp;currency=CNY" target="_blank" rel="noopener">⚡ 免登录直接支付</a>
    </div>
  </section>`, hub, hub, hub, hub)
		trustBlock = `
  <section class="trust">
    <div class="trust-item"><b>Ed25519 离线数字验签</b>签发后断网也可长期稳定运行，绝不依赖外网心跳检测。</div>
    <div class="trust-item"><b>更换服务器自助迁移</b>在思锐云商城一键解绑旧设备即可释放名额，30 天内支持自助换绑 3 次。</div>
    <div class="trust-item"><b>到期平滑回退不锁数据</b>订阅到期享有 7 天宽限期，超期后仅回退开源社区版，历史监控数据完整保留。</div>
  </section>`
	}
	mcDownloadLink := ""
	if !isActivated {
		mcDownloadLink = fmt.Sprintf(`<a class="btn btn-outline btn-sm" href="%s/portal/licenses" target="_blank" rel="noopener">去下载 .lic ↗</a>`, hub)
	}
	heroRemoveAction := ""
	if isActivated && removeBtnHTML != "" {
		heroRemoveAction = `<div style="margin-top:16px">` + removeBtnHTML + `</div>`
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>授权中心 · openaiops 智能运维平台</title>
<style>
:root{--bg:#f4f7fe;--card:#ffffff;--ink:#0f172a;--muted:#64748b;--line:#e2e8f0;--brand:#2563eb;--brand-dark:#1d4ed8;--ok:#059669;--warn:#d97706;--err:#dc2626;--radius:16px}
*{box-sizing:border-box}html,body{margin:0;padding:0;background:var(--bg);color:var(--ink);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;line-height:1.55;-webkit-font-smoothing:antialiased}
.topbar{background:#fff;border-bottom:1px solid var(--line);position:sticky;top:0;z-index:20}
.topbar-in{max-width:1080px;margin:0 auto;padding:14px 20px;display:flex;align-items:center;justify-content:space-between;gap:12px}
.brand{display:flex;align-items:center;gap:10px;font-weight:700;font-size:15px;color:var(--ink);text-decoration:none}
.brand-dot{width:30px;height:30px;border-radius:9px;background:linear-gradient(135deg,#2563eb,#1d4ed8);color:#fff;display:grid;place-items:center;font-weight:800;font-size:13px;letter-spacing:.02em}
.top-acts{display:flex;align-items:center;gap:10px;flex-wrap:wrap}
.wrap{max-width:1080px;margin:0 auto;padding:28px 20px 56px}
.hero{background:linear-gradient(135deg,#0f172a 0%%,#1e3a8a 60%%,#2563eb 100%%);color:#fff;border-radius:20px;padding:28px 30px;box-shadow:0 20px 44px -20px rgba(15,23,42,.45);margin-bottom:24px}
.hero-top{display:flex;align-items:flex-start;justify-content:space-between;gap:16px;flex-wrap:wrap}
.pill{display:inline-flex;align-items:center;gap:6px;padding:5px 12px;border-radius:999px;font-size:12px;font-weight:600;margin-bottom:12px}
.pill-comm{background:rgba(255,255,255,.15);color:#e2e8f0}.pill-ok{background:rgba(16,185,129,.22);color:#a7f3d0;border:1px solid rgba(16,185,129,.35)}
.pill-warn{background:rgba(245,158,11,.24);color:#fde68a;border:1px solid rgba(245,158,11,.35)}.pill-demo{background:rgba(99,102,241,.28);color:#c7d2fe}
.hero h1{margin:0 0 6px;font-size:26px;letter-spacing:-.02em}.hero p{margin:0;color:rgba(226,232,240,.88);font-size:14px}
.hero-meta{display:flex;flex-wrap:wrap;gap:18px;margin-top:16px;padding-top:16px;border-top:1px solid rgba(255,255,255,.14);font-size:13px;color:rgba(226,232,240,.82)}
.hero-meta strong{color:#fff;font-weight:600;margin-left:4px}
.hero-note{margin-top:12px;background:rgba(255,255,255,.12);border-radius:10px;padding:9px 12px;font-size:13px;color:#fef3c7}
.quota-grid{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:10px;margin-top:18px}
.quota{background:rgba(255,255,255,.1);border:1px solid rgba(255,255,255,.14);border-radius:12px;padding:11px 14px}
.quota span{display:block;font-size:11px;color:rgba(226,232,240,.75)}.quota b{display:block;font-size:15px;font-weight:700;margin-top:2px;font-variant-numeric:tabular-nums}
.sec-head{display:flex;align-items:flex-end;justify-content:space-between;gap:12px;margin:26px 0 14px;flex-wrap:wrap}
.sec-head h2{margin:0;font-size:18px;font-weight:700}.sec-head p{margin:2px 0 0;font-size:13px;color:var(--muted)}
.plans{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:16px}
.plan{background:var(--card);border:1px solid var(--line);border-radius:var(--radius);padding:22px;display:flex;flex-direction:column;position:relative;transition:transform .16s ease,box-shadow .16s ease}
.plan:hover{transform:translateY(-2px);box-shadow:0 16px 32px -18px rgba(37,99,235,.28)}
.plan.rec{border:2px solid var(--brand);box-shadow:0 18px 36px -20px rgba(37,99,235,.35)}
.ribbon{position:absolute;top:14px;right:14px;background:linear-gradient(135deg,#2563eb,#1d4ed8);color:#fff;font-size:11px;font-weight:700;padding:4px 10px;border-radius:999px}
.plan-name{font-size:16px;font-weight:700;margin:0 0 4px}.plan-sub{font-size:12px;color:var(--muted);margin:0 0 14px}
.price{font-size:30px;font-weight:800;letter-spacing:-.02em;font-variant-numeric:tabular-nums;margin:0 0 14px;color:var(--ink)}
.price small{font-size:13px;font-weight:500;color:var(--muted);margin-left:4px}
.feat{list-style:none;padding:0;margin:0 0 18px;flex:1;display:flex;flex-direction:column;gap:8px;font-size:13px;color:#334155}
.feat li::before{content:"✓";color:var(--ok);font-weight:700;margin-right:8px}
.dual{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:18px;margin-top:8px}
.card{background:var(--card);border:1px solid var(--line);border-radius:var(--radius);padding:24px;box-shadow:0 12px 28px -18px rgba(15,23,42,.1)}
.card h3{margin:0 0 6px;font-size:17px;font-weight:700;display:flex;align-items:center;gap:8px}
.step-tag{background:#eff6ff;color:var(--brand);font-size:11px;font-weight:700;padding:2px 8px;border-radius:999px}
.muted{color:var(--muted);font-size:13px;margin:0 0 16px}
label.lbl{display:block;font-size:12px;font-weight:600;color:#334155;margin:10px 0 6px}
input,textarea{width:100%%;background:#f8fafc;border:1px solid #cbd5e1;color:var(--ink);border-radius:10px;padding:11px 13px;font-size:14px;outline:none;transition:border-color .15s,box-shadow .15s}
input:focus,textarea:focus{background:#fff;border-color:var(--brand);box-shadow:0 0 0 3px rgba(37,99,235,.14)}
.code-inp{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:16px;font-weight:700;letter-spacing:.08em;text-transform:uppercase;text-align:center}
.mc-box{display:flex;align-items:center;justify-content:space-between;gap:10px;background:#f8fafc;border:1px solid var(--line);border-radius:10px;padding:10px 12px;margin-bottom:14px}
.mc-code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:13px;font-weight:700;color:var(--ink);word-break:break-all}
.dropzone{border:1.5px dashed #93c5fd;background:#f8fbff;border-radius:12px;padding:16px;text-align:center;cursor:pointer;transition:background .15s,border-color .15s;margin-bottom:12px}
.dropzone:hover,.dropzone.drag{background:#eff6ff;border-color:var(--brand)}
.dropzone strong{display:block;font-size:13px;color:var(--brand)}.dropzone span{font-size:12px;color:var(--muted)}
.file-badge{display:none;margin-top:8px;font-size:12px;font-weight:600;color:var(--ok)}
.btn{display:inline-flex;align-items:center;justify-content:center;gap:6px;border:0;border-radius:10px;padding:10px 16px;font-size:14px;font-weight:600;cursor:pointer;text-decoration:none;transition:background .15s,transform .1s}
.btn:disabled{opacity:.6;cursor:not-allowed}
.btn-primary{background:var(--brand);color:#fff}.btn-primary:hover{background:var(--brand-dark)}
.btn-soft{background:#eff6ff;color:var(--brand)}.btn-soft:hover{background:#dbeafe}
.btn-outline{background:#fff;color:var(--ink);border:1px solid #cbd5e1}.btn-outline:hover{background:#f8fafc}
.btn-danger-ghost{background:#fef2f2;color:var(--err);border:1px solid #fecaca}.btn-danger-ghost:hover{background:#fee2e2}
.btn-full{width:100%%}.btn-sm{padding:7px 11px;font-size:12px;border-radius:8px}
.btn-row{display:flex;gap:10px;align-items:center;flex-wrap:wrap;margin-top:12px}
details.legacy{margin-top:14px;border-top:1px solid var(--line);padding-top:12px}
details.legacy summary{cursor:pointer;font-size:12px;color:var(--muted);user-select:none}
.msg{margin-top:12px;font-size:13px;padding:10px 12px;border-radius:10px;display:none}
.msg.show{display:block}.msg.ok{background:#ecfdf5;color:#065f46;border:1px solid #a7f3d0}.msg.err{background:#fef2f2;color:#991b1b;border:1px solid #fecaca}.msg.info{background:#eff6ff;color:#1e40af;border:1px solid #bfdbfe}
.trust{margin-top:24px;display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:12px}
.trust-item{background:#fff;border:1px solid var(--line);border-radius:12px;padding:13px 15px;font-size:12px;color:var(--muted)}
.trust-item b{display:block;color:var(--ink);font-size:13px;margin-bottom:2px}
@media(max-width:860px){.plans,.dual,.quota-grid,.trust{grid-template-columns:1fr}}
</style></head><body>
<header class="topbar"><div class="topbar-in">
  <a class="brand" href="/"><span class="brand-dot">AI</span><span>openaiops · 授权中心</span></a>
  <div class="top-acts">
    <a class="btn btn-outline btn-sm" href="/">← 返回控制台</a>
    %s
  </div>
</div></header>
<main class="wrap" id="upgradeApp"
  data-activate-url="/api/v1/admin/license/activate"
  data-install-url="/api/v1/admin/license"
  data-install-method="POST"
  data-delete-url="/api/v1/admin/license"
  data-csrf-mode="aiops"
  data-login-url="/">
  <section class="hero">
    <div class="hero-top">
      <div>
        <span class="pill %s">%s</span>
        <h1>%s</h1>
        <p>%s</p>
      </div>
    </div>
    <div class="quota-grid">
      <div class="quota"><span>纳管主机上限</span><b>%s</b></div>
      <div class="quota"><span>AI 智能诊断与看板</span><b>%s</b></div>
      <div class="quota"><span>自动化编排剧本</span><b>%s</b></div>
      <div class="quota"><span>移动端 App 接入</span><b>%s</b></div>
    </div>
    %s%s%s
  </section>
  %s
  %s
  <section class="dual">
    <div class="card">
      <h3><span class="step-tag">方式一 · 推荐</span> %s</h3>
      <p class="muted">%s</p>
      <label class="lbl" for="actCode">%s</label>
      <input id="actCode" class="code-inp" maxlength="29" autocomplete="off" placeholder="XXXXX-XXXXX-XXXXX-XXXXX">
      <div class="btn-row">
        <button type="button" class="btn btn-primary btn-full" id="btnOnline">%s</button>
      </div>
      %s
      <div id="msgOnline" class="msg" role="status"></div>
    </div>

    <div class="card">
      <h3><span class="step-tag">方式二 · 内网适用</span> %s</h3>
      <p class="muted">%s</p>
      <label class="lbl">本机机器码（Machine Code）</label>
      <div class="mc-box">
        <span class="mc-code" id="mcText">%s</span>
        <div style="display:flex;gap:6px;flex-shrink:0">
          <button type="button" class="btn btn-soft btn-sm" id="btnCopyMc">复制机器码</button>
          %s
        </div>
      </div>
      <div class="dropzone" id="dropzone" tabindex="0" role="button" aria-label="点击或拖拽上传 .lic 授权文件">
        <strong>点击选择或拖拽 .lic 授权文件到此处</strong>
        <span>支持 .lic / .txt 文本，系统将在浏览器本地读取后交由服务端 Ed25519 离线验签</span>
        <div class="file-badge" id="fileBadge"></div>
        <input type="file" id="licFile" accept=".lic,.txt,.json,text/plain" style="display:none">
      </div>
      <label class="lbl" for="licText">或直接粘贴 License Token 内容</label>
      <textarea id="licText" rows="3" spellcheck="false" placeholder="AIOPS-LIC1.eyJ..."></textarea>
      <div class="btn-row">
        <button type="button" class="btn btn-primary" id="btnOffline">✓ 验证并立即导入</button>
        %s
      </div>
      <div id="msgOffline" class="msg" role="status"></div>
    </div>
  </section>
  %s
  %s
</main>
<script src="/upgrade.js" defer></script>
</body></html>`,
		topStoreBtn, pillCls, pillText, html.EscapeString(heroTitle), html.EscapeString(heroSubtitle),
		hostQuota, boolText(st.Limits.AllowAI), boolText(st.Limits.AllowPlaybook), boolText(st.Limits.AllowMobileApp),
		metaHTML, reasonHTML, heroRemoveAction,
		plansBlock, dualOpen,
		onlineCardTitle, onlineCardDesc, onlineCodeLabel, onlineBtnText, legacyBlock,
		offlineCardTitle, offlineCardDesc,
		html.EscapeString(st.MachineCode), mcDownloadLink, removeBtnHTML,
		dualClose, trustBlock)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func (s *Server) handleUpgradeJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, unifiedUpgradeJS)
}

const unifiedUpgradeJS = `(function(){
  const root = document.getElementById('upgradeApp');
  if (!root) return;
  const cfg = {
    activateUrl: root.dataset.activateUrl,
    installUrl: root.dataset.installUrl,
    installMethod: root.dataset.installMethod || 'POST',
    deleteUrl: root.dataset.deleteUrl,
    csrfMode: root.dataset.csrfMode || 'none',
    loginUrl: root.dataset.loginUrl || '/'
  };

  function showMsg(el, type, text, withLogin) {
    if (!el) return;
    el.className = 'msg show ' + type;
    el.textContent = text;
    if (withLogin) {
      const a = document.createElement('a');
      a.href = cfg.loginUrl;
      a.textContent = ' 前往管理员登录 →';
      a.style.marginLeft = '6px';
      a.style.fontWeight = '700';
      a.style.color = 'inherit';
      el.appendChild(a);
    }
  }

  function buildHeaders() {
    const h = { 'Content-Type': 'application/json' };
    if (cfg.csrfMode === 'aiops') h['X-Requested-With'] = 'AIOps-Console';
    if (cfg.csrfMode === 'ueps') h['X-PS-Request'] = '1';
    return h;
  }

  const codeInp = document.getElementById('actCode');
  if (codeInp) {
    codeInp.addEventListener('input', function () {
      const raw = codeInp.value.toUpperCase().replace(/[^A-Z0-9]/g, '').slice(0, 20);
      codeInp.value = raw.replace(/(.{5})(?=.)/g, '$1-');
    });
  }

  const btnCopy = document.getElementById('btnCopyMc');
  const mcText = document.getElementById('mcText');
  if (btnCopy && mcText) {
    btnCopy.addEventListener('click', async function () {
      const val = mcText.textContent.trim();
      try {
        await navigator.clipboard.writeText(val);
      } catch (_) {
        const ta = document.createElement('textarea');
        ta.value = val;
        document.body.appendChild(ta);
        ta.select();
        document.execCommand('copy');
        document.body.removeChild(ta);
      }
      const old = btnCopy.textContent;
      btnCopy.textContent = '已复制 ✓';
      setTimeout(function () { btnCopy.textContent = old; }, 1600);
    });
  }

  const dz = document.getElementById('dropzone');
  const fileInp = document.getElementById('licFile');
  const licText = document.getElementById('licText');
  const fileBadge = document.getElementById('fileBadge');
  function loadLicFile(file) {
    if (!file) return;
    const reader = new FileReader();
    reader.onload = function () {
      if (licText) licText.value = String(reader.result || '').trim();
      if (fileBadge) {
        fileBadge.textContent = '✓ 已读取文件：' + file.name;
        fileBadge.style.display = 'block';
      }
    };
    reader.readAsText(file);
  }
  if (dz && fileInp) {
    dz.addEventListener('click', function () { fileInp.click(); });
    dz.addEventListener('keydown', function (e) { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); fileInp.click(); } });
    fileInp.addEventListener('change', function () { if (fileInp.files && fileInp.files[0]) loadLicFile(fileInp.files[0]); });
    dz.addEventListener('dragover', function (e) { e.preventDefault(); dz.classList.add('drag'); });
    dz.addEventListener('dragleave', function () { dz.classList.remove('drag'); });
    dz.addEventListener('drop', function (e) {
      e.preventDefault();
      dz.classList.remove('drag');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) loadLicFile(e.dataTransfer.files[0]);
    });
  }

  const btnOnline = document.getElementById('btnOnline');
  const msgOnline = document.getElementById('msgOnline');
  if (btnOnline) {
    btnOnline.addEventListener('click', async function () {
      const code = (codeInp && codeInp.value || '').trim();
      const email = (document.getElementById('actEmail')?.value || '').trim();
      const password = document.getElementById('actPwd')?.value || '';
      const totp = (document.getElementById('actTotp')?.value || '').trim();
      if (!code) { showMsg(msgOnline, 'err', '请先输入 20 位激活码'); return; }
      btnOnline.disabled = true;
      showMsg(msgOnline, 'info', '正在在线验证激活密钥并校验 Ed25519 签名...');
      try {
        const r = await fetch(cfg.activateUrl, {
          method: 'POST',
          headers: buildHeaders(),
          body: JSON.stringify({ activation_code: code, activationCode: code, email: email, password: password, totp: totp })
        });
        const d = await r.json().catch(function () { return {}; });
        if (r.ok) {
          showMsg(msgOnline, 'ok', '✓ 商业授权激活成功！正在刷新授权状态...');
          setTimeout(function () { location.reload(); }, 900);
        } else {
          showMsg(msgOnline, 'err', d.error || ('激活失败（HTTP ' + r.status + '），请确认已以管理员身份登录本平台'), r.status === 401 || r.status === 403);
        }
      } catch (e) {
        showMsg(msgOnline, 'err', '网络请求失败：' + (e && e.message || e));
      } finally {
        btnOnline.disabled = false;
      }
    });
  }

  const btnOffline = document.getElementById('btnOffline');
  const msgOffline = document.getElementById('msgOffline');
  if (btnOffline) {
    btnOffline.addEventListener('click', async function () {
      const raw = (licText && licText.value || '').trim();
      if (!raw) { showMsg(msgOffline, 'err', '请先拖入 .lic 授权文件或粘贴 License 内容'); return; }
      btnOffline.disabled = true;
      showMsg(msgOffline, 'info', '正在离线校验 Ed25519 签名并导入...');
      try {
        const r = await fetch(cfg.installUrl, {
          method: cfg.installMethod,
          headers: buildHeaders(),
          body: JSON.stringify({ license: raw })
        });
        const d = await r.json().catch(function () { return {}; });
        if (r.ok) {
          showMsg(msgOffline, 'ok', '✓ 离线授权验签通过并已生效！正在刷新...');
          setTimeout(function () { location.reload(); }, 900);
        } else {
          showMsg(msgOffline, 'err', d.error || ('导入失败（HTTP ' + r.status + '），请确认已以管理员身份登录本平台'), r.status === 401 || r.status === 403);
        }
      } catch (e) {
        showMsg(msgOffline, 'err', '网络请求失败：' + (e && e.message || e));
      } finally {
        btnOffline.disabled = false;
      }
    });
  }

  const btnRemove = document.getElementById('btnRemove');
  if (btnRemove) {
    btnRemove.addEventListener('click', async function () {
      if (!confirm('确认移除本机商业授权？移除后将平滑回退至开源社区版，绝不删除历史数据。')) return;
      btnRemove.disabled = true;
      try {
        const r = await fetch(cfg.deleteUrl, { method: 'DELETE', headers: buildHeaders() });
        const d = await r.json().catch(function () { return {}; });
        if (r.ok) {
          showMsg(msgOffline, 'ok', '已移除授权，正在刷新...');
          setTimeout(function () { location.reload(); }, 800);
        } else {
          showMsg(msgOffline, 'err', d.error || ('移除失败（HTTP ' + r.status + '）'), r.status === 401 || r.status === 403);
        }
      } finally {
        btnRemove.disabled = false;
      }
    });
  }
})();
`
