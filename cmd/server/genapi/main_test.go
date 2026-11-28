package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// OpenAPI requires operationIds to be unique; handlers mounted on several
// routes (aliases) used to emit the same id once per route.
func TestOperationIDsUniqueForAliasedHandlers(t *testing.T) {
	routes := []route{
		{Method: "POST", Path: "/api/v1/chat", Handler: "s.handleAIChat"},
		{Method: "POST", Path: "/api/v1/ai/chat", Handler: "s.handleAIChat"},
		{Method: "GET", Path: "/api/v1/hosts", Handler: "s.handleHosts"},
		{Method: "GET", Path: "/api/v1/x", Handler: "(inline func)"},
		{Method: "POST", Path: "/api/v1/y", Handler: "(inline func)"},
	}
	ids := operationIDs(routes)
	seen := map[string]bool{}
	for _, r := range routes {
		id := ids[r]
		if id == "" || seen[id] {
			t.Fatalf("operationId %q for %s %s is empty or duplicated (%v)", id, r.Method, r.Path, ids)
		}
		seen[id] = true
	}
	if got := ids[routes[2]]; got != "s_handleHosts" {
		t.Fatalf("a handler used once keeps its plain id, got %q", got)
	}
}

// The generated document for the real route table must not contain duplicate
// operationIds either.
func TestGeneratedSpecHasUniqueOperationIDs(t *testing.T) {
	routes, err := extractRoutes(filepath.Join("..", "handlers.go"))
	if err != nil {
		t.Fatalf("extract routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no routes extracted")
	}
	spec, err := buildSpec(routes)
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^\s*operationId: (\S+)$`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(spec), -1) {
		if seen[m[1]] {
			t.Fatalf("duplicate operationId %q in generated spec", m[1])
		}
		seen[m[1]] = true
	}
}

// The committed docs/api/openapi.yaml must match the route table (the CI
// `genapi --check` gate).
func TestCommittedSpecUpToDate(t *testing.T) {
	routes, err := extractRoutes(filepath.Join("..", "handlers.go"))
	if err != nil {
		t.Fatalf("extract routes: %v", err)
	}
	spec, err := buildSpec(routes)
	if err != nil {
		t.Fatal(err)
	}
	existing, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read committed spec: %v", err)
	}
	norm := func(b []byte) string { return strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")) }
	if norm(existing) != norm(spec) {
		t.Fatal("docs/api/openapi.yaml is out of date — run `go run ./cmd/server/genapi`")
	}
}
