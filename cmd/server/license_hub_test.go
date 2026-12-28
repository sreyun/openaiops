package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func signTestLicense(t *testing.T, priv ed25519.PrivateKey, c licenseClaims) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestOpenAIOpsLicenseHub(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)

	// 1. Unlicensed -> Community (5 hosts, AI/Playbook off)
	st := verifyHubLicenseToken([]ed25519.PublicKey{pub}, "", now)
	if st.Edition != "community" || st.Limits.MaxHosts != 5 || st.Limits.AllowAI || st.Limits.AllowPlaybook {
		t.Fatalf("unexpected community status: %+v", st)
	}

	// 2. Valid Pro monthly license -> 50 hosts + AI + Playbook unlocked
	tok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-2026-001",
		Product:   "openaiops",
		Edition:   "pro",
		Plan:      "pro-month",
		Customer:  "Acme Ops",
		MaxHosts:  50,
		ExpiresAt: json.RawMessage(`1783641600`),
		GraceDays: 7,
	})
	st2 := verifyHubLicenseToken([]ed25519.PublicKey{pub}, "AIOPS-LIC1."+tok, now)
	if st2.State != "valid" || st2.Edition != "pro" || st2.Limits.MaxHosts != 50 || !st2.Limits.AllowAI || !st2.Limits.AllowPlaybook || st2.Perpetual {
		t.Fatalf("unexpected pro status: %+v", st2)
	}

	// 2b. Perpetual buyout token with expires_at: 0
	perpTok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-2026-PERP",
		Product:   "openaiops",
		Edition:   "pro",
		Plan:      "pro-perpetual",
		Customer:  "Buyout Inc",
		ExpiresAt: json.RawMessage(`0`),
	})
	stPerp := verifyHubLicenseToken([]ed25519.PublicKey{pub}, "AIOPS-LIC1."+perpTok, now)
	if stPerp.State != "valid" || !stPerp.Perpetual || stPerp.Edition != "pro" {
		t.Fatalf("unexpected perpetual status: %+v", stPerp)
	}

	// 3. Expired past grace -> falls back to Community
	expired := signTestLicense(t, priv, licenseClaims{
		Product:   "openaiops",
		Edition:   "pro",
		ExpiresAt: json.RawMessage(`"` + now.Add(-10*24*time.Hour).Format(time.RFC3339) + `"`),
		GraceDays: 7,
	})
	st3 := verifyHubLicenseToken([]ed25519.PublicKey{pub}, expired, now)
	if st3.State != "expired" || st3.Edition != "community" || st3.Limits.MaxHosts != 5 {
		t.Fatalf("unexpected expired status: %+v", st3)
	}

	// 4. Wrong product rejected
	wrong := signTestLicense(t, priv, licenseClaims{Product: "netsa", Edition: "pro", Perpetual: true})
	st4 := verifyHubLicenseToken([]ed25519.PublicKey{pub}, wrong, now)
	if st4.State != "invalid" || st4.Edition != "community" {
		t.Fatalf("expected invalid for wrong product: %+v", st4)
	}

	// 5. Passwordless activation code flow calls /api/v1/client/activate-code
	var gotPath string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"file": "AIOPS-LIC1." + perpTok})
	}))
	defer hub.Close()
	gotFile, err := activateHubByCode(context.Background(), hub.URL, "AAAAA-BBBBB-CCCCC-DDDDD", "MC-TEST12345678")
	if err != nil || gotPath != "/api/v1/client/activate-code" || !strings.HasPrefix(gotFile, "AIOPS-LIC1.") {
		t.Fatalf("activateHubByCode failed: path=%q file=%q err=%v", gotPath, gotFile, err)
	}
}
