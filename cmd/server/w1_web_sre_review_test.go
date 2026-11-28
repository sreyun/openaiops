package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// W1 r1-1: saving the AI settings dialog keeps fields the form does not send.
func TestSetAIConfigKeepsOmittedFields(t *testing.T) {
	srv, tok := newTestServer(t)
	c := srv.cfg.AIConfig()
	c.MaxTokens = 2048
	c.FallbackModels = "qwen-plus,qwen-turbo"
	c.MaxCostPerQueryCNY = 0.5
	if err := srv.cfg.SetAIConfig(c); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai/config", strings.NewReader(`{"enabled":true,"model":"qwen-max"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	srv.handleSetAIConfig(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rr.Code, rr.Body.String())
	}
	got := srv.cfg.AIConfig()
	if got.Model != "qwen-max" || got.MaxTokens != 2048 || got.FallbackModels != "qwen-plus,qwen-turbo" || got.MaxCostPerQueryCNY != 0.5 {
		t.Fatalf("omitted fields reset: %+v", got)
	}
}

// W1 r1-11: alert governance rules are admin-only to write.
func TestGovernanceWriteAdminOnly(t *testing.T) {
	srv, _ := newTestServer(t)
	post := httptest.NewRequest(http.MethodPost, "/api/v1/alerts/governance", nil)
	if srv.routeAllowed(post, RoleOperator) {
		t.Fatal("operator may rewrite alert governance")
	}
	if !srv.routeAllowed(post, RoleAdmin) {
		t.Fatal("admin denied")
	}
	if !srv.routeAllowed(httptest.NewRequest(http.MethodGet, "/api/v1/alerts/governance", nil), RoleViewer) {
		t.Fatal("viewer cannot read governance")
	}
}
