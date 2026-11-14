package main

import (
	"strings"
	"testing"
)

// A datasource request above the cap must get the cap, not the 200-row default.
func TestClampSQLReadLimitOverflowReturnsCap(t *testing.T) {
	cases := map[int]int{
		-5: 200, 0: 200, 1: 1, 50: 50, 2000: 2000, 2001: 2000, 5000: 2000, 1 << 30: 2000,
	}
	for in, want := range cases {
		if got := clampSQLReadLimit(in); got != want {
			t.Errorf("clampSQLReadLimit(%d) = %d, want %d", in, got, want)
		}
	}
}

// The datasource / dashboard / SREyun helpers append the cap instead of wrapping
// the statement in a derived table (duplicate output columns made that fail with
// MySQL 1060 / PostgreSQL "column specified more than once", and PostgreSQL SHOW
// could not be wrapped at all).
func TestDatasourceReadSQLAppendsLimit(t *testing.T) {
	cases := []struct {
		in       string
		postgres bool
		want     string
	}{
		{"SELECT a.id, b.id FROM a JOIN b ON a.k = b.k", false, "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k\nLIMIT 200"},
		{"SELECT a.id, b.id FROM a JOIN b ON a.k = b.k", true, "SELECT a.id, b.id FROM a JOIN b ON a.k = b.k\nLIMIT 200"},
		// An identifier containing "limit" is not a LIMIT clause.
		{"SELECT limit_amount FROM quotas", false, "SELECT limit_amount FROM quotas\nLIMIT 200"},
		// An inner LIMIT does not bound the outer result.
		{"SELECT * FROM (SELECT id FROM t LIMIT 10) x JOIN y ON x.id = y.id", true,
			"SELECT * FROM (SELECT id FROM t LIMIT 10) x JOIN y ON x.id = y.id\nLIMIT 200"},
		// The user's own outer LIMIT is respected; the trailing ';' is dropped.
		{"SELECT * FROM t ORDER BY id LIMIT 5;", false, "SELECT * FROM t ORDER BY id LIMIT 5"},
		{"SELECT * FROM t ORDER BY id LIMIT ALL", true, "SELECT * FROM t ORDER BY id LIMIT ALL"},
		// SHOW / DESC run unchanged.
		{"SHOW search_path", true, "SHOW search_path"},
		{"SHOW TABLES", false, "SHOW TABLES"},
		{"DESC users", false, "DESC users"},
		// A trailing line comment must not swallow the cap.
		{"SELECT 1 -- note", false, "SELECT 1 -- note\nLIMIT 200"},
	}
	for _, c := range cases {
		got := datasourceReadSQL(c.in, 200, c.postgres)
		if got != c.want {
			t.Errorf("datasourceReadSQL(%q, pg=%v) = %q, want %q", c.in, c.postgres, got, c.want)
		}
		if strings.Contains(got, "_aiops_q") {
			t.Errorf("datasourceReadSQL(%q) must not wrap in a derived table: %q", c.in, got)
		}
	}
}

// The PostgreSQL / MySQL lexer-desync bypasses must be rejected by the panel
// helpers before any connection is opened.
func TestDatasourceHelpersRejectLexerDesyncBeforeDial(t *testing.T) {
	conn := MySQLConnection{Host: "127.0.0.1", Port: 1, User: "u", Database: "d"}
	pg := []string{
		`WITH a AS (SELECT 'x\' AS v), b AS (DELETE FROM orders RETURNING 1) SELECT * FROM a, b LIMIT 1 -- '`,
		`WITH a AS (SELECT 1 # 1 AS limit_x), b AS (DELETE FROM orders RETURNING 1) SELECT * FROM a, b`,
		`SELECT dblink_send_query('c', 'DELETE FROM orders')`,
	}
	for _, q := range pg {
		_, _, err := pgQueryReadOnly(conn, q, 10)
		if err == nil || !strings.Contains(err.Error(), "只读") {
			t.Errorf("pgQueryReadOnly must reject %q at the gate, got %v", q, err)
		}
	}
	my := []string{
		`SELECT 1--1 INTO OUTFILE '/tmp/x'`,
		`SELECT "\"", 1 INTO OUTFILE '/tmp/x' -- "`,
	}
	for _, q := range my {
		_, _, err := mysqlQueryReadOnly(conn, q, 10)
		if err == nil || !strings.Contains(err.Error(), "只读") {
			t.Errorf("mysqlQueryReadOnly must reject %q at the gate, got %v", q, err)
		}
	}
}
