package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOpenAIOpsLicenseV121Hardening(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	mc := "MC-OPENAIOPS-TEST01"

	// 1. Negative expires_at rejected (never treated as perpetual)
	negTok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-NEG-1",
		Product:   "openaiops",
		Edition:   "pro",
		ExpiresAt: json.RawMessage(`-100`),
	})
	if st := verifyHubLicenseToken([]ed25519.PublicKey{pub}, "AIOPS-LIC1."+negTok, now); st.State != "invalid" || st.Edition != "community" {
		t.Fatalf("negative expires_at accepted: %+v", st)
	}

	// 2. Machine binding mismatch rejected
	boundTok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-MC-1",
		Product:   "openaiops",
		Edition:   "pro",
		InstallID: "MC-OTHER-MACHINE",
		IssuedAt:  now.Add(-time.Hour).Unix(),
		ExpiresAt: json.RawMessage(`0`),
	})
	if st := verifyHubLicenseTokenWithOptions([]ed25519.PublicKey{pub}, nil, "AIOPS-LIC1."+boundTok, mc, now, 0); st.State != "invalid" {
		t.Fatalf("wrong machine_code accepted: %+v", st)
	}

	// 3. Revoked KID rejected
	revTok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-REV-1",
		KeyID:     "2026-revoked",
		Product:   "openaiops",
		Edition:   "pro",
		IssuedAt:  now.Add(-time.Hour).Unix(),
		ExpiresAt: json.RawMessage(`0`),
	})
	entries := []licensePublicKeyEntry{{KID: "2026-revoked", PublicKey: pubB64, Status: "revoked"}}
	if st := verifyHubLicenseTokenWithOptions([]ed25519.PublicKey{pub}, entries, "AIOPS-LIC1."+revTok, mc, now, 0); st.State != "invalid" {
		t.Fatalf("revoked key accepted: %+v", st)
	}

	// 4. Clock rollback detected
	okTok := signTestLicense(t, priv, licenseClaims{
		ID:        "AIOPS-OK-1",
		KeyID:     "2026-live",
		Product:   "openaiops",
		Edition:   "pro",
		InstallID: mc,
		IssuedAt:  now.Add(-time.Hour).Unix(),
		ExpiresAt: json.RawMessage(`0`),
	})
	if st := verifyHubLicenseTokenWithOptions([]ed25519.PublicKey{pub}, nil, "AIOPS-LIC1."+okTok, mc, now, now.Add(2*time.Hour).Unix()); st.State != "clock_tampered" || !st.ClockTampered {
		t.Fatalf("expected clock_tampered, got %+v", st)
	}

	// 5. ActivateByCodeWithToken returns lhd_ token + VerifyOnlineWithProof checks Ed25519 receipt and follows replaced_by
	mode := "forged"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/activate-code":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"file":         "AIOPS-LIC1." + okTok,
				"verify_token": "lhd_aiops_tok_1",
			})
		case "/api/v1/client/verify":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if mode == "forged" {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "valid", "server_time": now.Unix(), "nonce": in["nonce"], "proof": "bad"})
				return
			}
			st, rep := "valid", ""
			if in["serial"] == "AIOPS-OK-1" {
				st, rep = "replaced", "AIOPS-OK-2"
			}
			msg := licenseVerifyReceiptMessage(in["serial"], in["machine_code"], st, rep, in["nonce"], now.Unix())
			sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": st, "replaced_by": rep, "server_time": now.Unix(),
				"key_id": "2026-live", "nonce": in["nonce"], "proof": sig,
			})
		}
	}))
	defer srv.Close()

	_, vtok, err := activateHubByCodeWithToken(context.Background(), srv.URL, "AAAAA-BBBBB-CCCCC-DDDDD", mc)
	if err != nil || vtok != "lhd_aiops_tok_1" {
		t.Fatalf("activateHubByCodeWithToken failed: vtok=%q err=%v", vtok, err)
	}
	if _, err := verifyHubOnlineWithProof(context.Background(), srv.URL, vtok, "AIOPS-OK-1", mc, []ed25519.PublicKey{pub}, nil, now); err == nil {
		t.Fatal("forged verify receipt was accepted")
	}
	mode = "replace"
	res, err := verifyHubOnlineWithProof(context.Background(), srv.URL, vtok, "AIOPS-OK-1", mc, []ed25519.PublicKey{pub}, nil, now)
	if err != nil || res.Status != "valid" {
		t.Fatalf("verifyHubOnlineWithProof replaced->valid failed: %+v %v", res, err)
	}
}
