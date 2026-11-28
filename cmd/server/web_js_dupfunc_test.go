package main

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The classic modules are concatenated into ONE script (/app.js), so a top-level
// function declared in two modules silently resolves to the later one. That
// already broke host batch folder selection (hosts.js folderSubtreeIds) and made
// the auto-remediation rule page drive the Prometheus rule UI (scrape.js
// renderRules / openRuleModal / saveRule shadowing sre.js).
func TestClassicJSNoDuplicateTopLevelFunctions(t *testing.T) {
	re := regexp.MustCompile(`^(?:async\s+)?function\s+([A-Za-z_$][\w$]*)\s*\(`)
	seen := map[string]string{}
	for _, m := range classicAppJSModules {
		b, err := webFS.ReadFile("web/js/" + m + ".js")
		if err != nil {
			t.Fatalf("read %s: %v", m, err)
		}
		for i, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
			if mm := re.FindStringSubmatch(line); mm != nil {
				where := m + ".js:" + strconv.Itoa(i+1)
				if prev, dup := seen[mm[1]]; dup {
					t.Errorf("function %s declared twice: %s and %s", mm[1], prev, where)
				}
				seen[mm[1]] = where
			}
		}
	}
}
