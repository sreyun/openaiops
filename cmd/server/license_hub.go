package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// LicenseHub (https://store.sreyun.com) Ed25519 商业授权校验与社区版能力收敛。
// 与思锐云全系产品统一协议一致：<base64url(json)>.<base64url(ed25519_sig)>。
// 缺省 / 过期 / 无效授权绝不锁死系统或删除数据，仅平滑回退至开源社区版。

const (
	licenseProductCode   = "openaiops"
	licenseDefaultHubURL = "https://store.sreyun.com"
	licenseDefaultPubKey = "neuCnGDwyz27+rC5THk0LS3/sTPoGfCXX4HI62GHiMo="
)

// enforceLicenseInTest 仅在 license_hub_test.go 中置为 true，避免影响既有功能单测。
var enforceLicenseInTest bool

type licenseLimits struct {
	MaxHosts     int  `json:"max_hosts"` // 0 = 不限
	AllowAI      bool `json:"allow_ai"`
	AllowPlaybook bool `json:"allow_playbook"`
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
	ID        string          `json:"id,omitempty"`
	Customer  string          `json:"customer"`
	Product   string          `json:"product,omitempty"`
	Serial    string          `json:"serial,omitempty"`
	Edition   string          `json:"edition,omitempty"`
	Plan      string          `json:"plan,omitempty"`
	Alg       string          `json:"alg,omitempty"`
	MaxHosts  int             `json:"max_hosts,omitempty"`
	ExpiresAt json.RawMessage `json:"expires_at,omitempty"`
	Expires   string          `json:"expires,omitempty"`
	GraceDays int             `json:"grace_days,omitempty"`
	Perpetual bool            `json:"perpetual,omitempty"`
	Limits    map[string]int  `json:"limits,omitempty"`
}

type licenseStatus struct {
	Edition     string        `json:"edition"`
	State       string        `json:"state"`
	Reason      string        `json:"reason,omitempty"`
	Serial      string        `json:"serial,omitempty"`
	Customer    string        `json:"customer,omitempty"`
	ExpiresAt   string        `json:"expires_at,omitempty"`
	Perpetual   bool          `json:"perpetual,omitempty"`
	Limits      licenseLimits `json:"limits"`
	MachineCode string        `json:"machine_code"`
	BuyURL      string        `json:"buy_url"`
	UpgradePath string        `json:"upgrade_path"`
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

func parseLicenseTimeRaw(raw json.RawMessage, fallback string) (time.Time, bool) {
	if len(raw) > 0 {
		var unix int64
		if json.Unmarshal(raw, &unix) == nil && unix > 0 {
			return time.Unix(unix, 0).UTC(), true
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if t, ok := parseLicenseTime(s); ok {
				return t, true
			}
		}
	}
	return parseLicenseTime(fallback)
}

func verifyHubLicenseToken(keys []ed25519.PublicKey, token string, now time.Time) licenseStatus {
	buyBase := licenseHubURL()
	if buyBase == "" {
		buyBase = licenseDefaultHubURL
	}
	base := licenseStatus{
		Edition:     "community",
		State:       "unlicensed",
		Limits:      communityLicenseLimits,
		BuyURL:      buyBase + "/products/" + licenseProductCode + "#plans",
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
	for _, k := range keys {
		if ed25519.Verify(k, body, sig) || ed25519.Verify(k, []byte(payloadStr), sig) {
			verified = true
			break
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
	base.Perpetual = c.Perpetual

	if !c.Perpetual {
		if exp, ok := parseLicenseTimeRaw(c.ExpiresAt, c.Expires); ok {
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
	}
	base.Edition = edition
	base.State = "valid"
	base.Limits = limits
	return base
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
			BuyURL:      licenseDefaultHubURL + "/products/" + licenseProductCode + "#plans",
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
	st := verifyHubLicenseToken(licenseTrustedKeys(), tok, time.Now())
	st.MachineCode = mc
	return st
}

func (s *Server) requirePro(feature string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := s.currentLicenseStatus()
		if st.Edition == "community" {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error":        fmt.Sprintf("%s属于 openaiops Pro 订阅版能力（¥59.9/月 或 ¥599/年，支持微信/支付宝），请前往 %s 扫码订阅后在本机 /upgrade 一键激活", feature, st.BuyURL),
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

func (s *Server) handleGetAdminLicense(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.currentLicenseStatus())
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
	st := verifyHubLicenseToken(licenseTrustedKeys(), tok, time.Now())
	if st.State != "valid" && st.State != "grace" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": st.Reason})
		return
	}
	p := s.licenseFilePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存 License 失败"})
		return
	}
	writeJSON(w, http.StatusOK, s.currentLicenseStatus())
}

func (s *Server) handleDeleteAdminLicense(w http.ResponseWriter, r *http.Request) {
	_ = os.Remove(s.licenseFilePath())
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
	if strings.TrimSpace(body.Email) == "" || body.Password == "" || code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请填写思锐云商店账号邮箱、密码和激活码"})
		return
	}
	base := licenseHubURL()
	if base == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前实例已关闭在线激活，请使用离线粘贴方式"})
		return
	}
	tok, err := activateHubOnline(r.Context(), base, strings.TrimSpace(body.Email), body.Password, strings.TrimSpace(body.TOTP), code, licenseMachineCode(s.licenseFilePath()))
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	st := verifyHubLicenseToken(licenseTrustedKeys(), tok, time.Now())
	if st.State != "valid" && st.State != "grace" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": st.Reason})
		return
	}
	p := s.licenseFilePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存 License 失败"})
		return
	}
	writeJSON(w, http.StatusOK, s.currentLicenseStatus())
}

func activateHubOnline(ctx context.Context, baseURL, email, password, totp, code, machineCode string) (string, error) {
	hc := &http.Client{Timeout: 15 * time.Second}
	call := func(path, bearer string, in, out any) error {
		b, _ := json.Marshal(in)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", licenseProductCode+"-licclient/1")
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
				Error struct{ Message string `json:"message"` } `json:"error"`
			}
			_ = json.Unmarshal(raw, &e)
			if e.Error.Message != "" {
				return errors.New(e.Error.Message)
			}
			return fmt.Errorf("LicenseHub 请求失败（HTTP %d）", res.StatusCode)
		}
		return json.Unmarshal(raw, out)
	}
	var loginOut struct{ Token string `json:"token"` }
	if err := call("/api/v1/client/login", "", map[string]string{"email": email, "password": password, "totp_code": totp, "label": "openaiops"}, &loginOut); err != nil {
		return "", err
	}
	var actOut struct{ File string `json:"file"` }
	if err := call("/api/v1/client/activate", loginOut.Token, map[string]string{
		"product": licenseProductCode, "activation_code": code, "machine_code": machineCode, "machine_name": "openaiops",
	}, &actOut); err != nil {
		return "", err
	}
	if strings.TrimSpace(actOut.File) == "" {
		return "", errors.New("商店未返回有效的 License 文件")
	}
	return actOut.File, nil
}

func (s *Server) handleUpgradePage(w http.ResponseWriter, r *http.Request) {
	st := s.currentLicenseStatus()
	badge := "当前版本：开源社区版（免费）"
	pillBg := "#1c2b4f;color:#93c5fd"
	if st.Edition != "community" {
		badge = "当前版本：" + strings.ToUpper(st.Edition) + "（有效）"
		pillBg = "#113b2d;color:#6ee7b7"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>openaiops Pro 升级与激活</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC",sans-serif;background:#0b1020;color:#e8eefc;margin:0;padding:32px 16px}
.wrap{max-width:760px;margin:0 auto}.card{background:#131b31;border:1px solid #243152;border-radius:14px;padding:24px;margin-bottom:18px}
h1{font-size:24px;margin:0 0 8px}h2{font-size:16px;margin:0 0 12px}.muted{color:#94a7cf;font-size:13px;line-height:1.6}
.pill{display:inline-block;padding:4px 12px;border-radius:999px;font-size:12px;background:%s;margin-bottom:14px}
.price{font-size:28px;font-weight:700;color:#60a5fa;margin:8px 0}.btn{display:inline-block;background:#2563eb;color:#fff;text-decoration:none;border:0;border-radius:8px;padding:10px 18px;font-size:14px;font-weight:600;cursor:pointer}
.btn.sec{background:#1e293b}input,textarea{width:100%%;box-sizing:border-box;background:#0b1224;border:1px solid #2c3c63;color:#e8eefc;border-radius:8px;padding:10px;margin:6px 0 12px;font-size:13px}
ul{padding-left:18px;margin:8px 0 16px;color:#c7d6f5;font-size:13px;line-height:1.8}.msg{margin-top:10px;font-size:13px}
</style></head><body><div class="wrap">
<div class="card"><span class="pill">%s</span><h1>升级 openaiops Pro</h1>
<p class="price">¥59.9 <span style="font-size:14px;font-weight:400;color:#94a7cf">/ 月 · 年付仅 ¥599（支持微信支付 / 支付宝）</span></p>
<ul><li>纳管主机额度从 5 台提升至 <strong>50 台</strong>（企业版不限）</li><li>解锁 <strong>AI 自动诊断、AI 辅助看板与自动化编排剧本执行</strong></li><li>解锁移动端 App 接入与 AGPL-3.0 商业使用豁免</li><li>到期绝不锁数据，平滑回退开源社区版</li></ul>
<a class="btn" href="%s" target="_blank" rel="noopener">微信 / 支付宝立即购买激活码 ↗</a>
<a class="btn sec" href="/" style="margin-left:8px">返回控制台</a></div>
<div class="card"><h2>方式一：10 秒一键在线激活（推荐）</h2>
<input id="email" placeholder="思锐云商店账号邮箱"><input id="pwd" type="password" placeholder="思锐云商店密码">
<input id="code" placeholder="购买获得的激活码">
<button class="btn" onclick="actOnline()">一键在线激活</button><div id="m1" class="msg"></div></div>
<div class="card"><h2>方式二：离线粘贴 License 激活</h2>
<p class="muted">本机安装标识：<code>%s</code></p>
<textarea id="lic" rows="4" placeholder="粘贴 License Token..."></textarea>
<button class="btn" onclick="actPaste()">立即生效</button><div id="m2" class="msg"></div></div>
</div><script>
async function actOnline(){const m=document.getElementById('m1');m.textContent='正在激活...';
const r=await fetch('/api/v1/admin/license/activate',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({email:email.value,password:pwd.value,activation_code:code.value})});
const d=await r.json().catch(()=>({}));m.textContent=r.ok?'激活成功！正在刷新...':(d.error||'激活失败，请确认已用管理员账号登录本系统');if(r.ok)setTimeout(()=>location.reload(),900);}
async function actPaste(){const m=document.getElementById('m2');m.textContent='正在校验...';
const r=await fetch('/api/v1/admin/license',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({license:lic.value})});
const d=await r.json().catch(()=>({}));m.textContent=r.ok?'激活成功！正在刷新...':(d.error||'激活失败，请确认已用管理员账号登录本系统');if(r.ok)setTimeout(()=>location.reload(),900);}
</script></body></html>`, pillBg, badge, st.BuyURL, st.MachineCode)
}
