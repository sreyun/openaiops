package sqltoolkit

import (
	"strings"
)

// StrictReadOnlyMySQL returns a non-empty rejection reason when sql is not a
// safe read-only MySQL workbench statement. Empty string means allowed.
//
// Comments and literals are delimited with MySQL's rules for the default
// sql_mode. When the server runs with NO_BACKSLASH_ESCAPES / ANSI_QUOTES, call
// StrictReadOnlyMySQLForSQLMode with the session's sql_mode as well.
func StrictReadOnlyMySQL(sql string) string {
	return strictReadOnly(sql, mysqlDefaultLex)
}

// StrictReadOnlyMySQLForSQLMode is StrictReadOnlyMySQL with the lexical rules the
// given sql_mode selects (SELECT @@SESSION.sql_mode): NO_BACKSLASH_ESCAPES makes
// '\' an ordinary character inside strings, ANSI_QUOTES turns "…" into an
// identifier. Both move string boundaries, so a statement that passes the
// default-mode gate can still hide text from it on such a server.
func StrictReadOnlyMySQLForSQLMode(sql, sqlMode string) string {
	return strictReadOnly(sql, mysqlLexForSQLMode(sqlMode))
}

// StrictReadOnlyPostgres returns a non-empty rejection reason when sql is not a
// safe read-only PostgreSQL workbench statement.
//
// The statement is checked under both string-literal modes PostgreSQL can run
// in (standard_conforming_strings on — the default — and off), and it must pass
// both: whichever mode the server uses, no write can hide inside a literal.
func StrictReadOnlyPostgres(sql string) string {
	return strictReadOnly(sql, pgStandardLex, pgLegacyLex)
}

func strictReadOnly(sql string, modes ...lexMode) string {
	raw := strings.TrimSpace(sql)
	if raw == "" {
		return "empty SQL"
	}
	// Single statement only (one trailing semicolon allowed). Counted on the raw
	// text, so a ';' inside a literal is rejected too (conservative).
	trimmed := raw
	if strings.Contains(trimmed, ";") {
		if strings.Count(trimmed, ";") > 1 || !strings.HasSuffix(trimmed, ";") {
			return "multiple statements"
		}
		trimmed = strings.TrimSuffix(trimmed, ";")
	}
	for _, m := range modes {
		if reason := strictReadOnlyLexed(trimmed, m); reason != "" {
			return reason
		}
	}
	return ""
}

func strictReadOnlyLexed(trimmed string, m lexMode) string {
	lx := lexSQL(trimmed, m)
	if lx.ambiguous {
		return "ambiguous comment: executable / hint comments must not contain quotes or nested comments"
	}
	if lx.unicodeIdent {
		return `unicode-escaped identifier (U&"…") not allowed`
	}
	flat := strings.ToLower(compactSpaces(lx.code))
	calls := strings.ToLower(compactSpaces(lx.calls))
	kw := firstWord(flat)
	switch kw {
	case "select", "with", "show", "desc", "describe", "values", "table", "explain":
		// ok
	default:
		return "not a read-only statement"
	}
	padded := " " + flat + " "

	// Locking / mutating SELECT clauses.
	for _, bad := range []string{
		" for update", " for share", " lock in share mode",
		" into outfile", " into dumpfile", " into ",
	} {
		if strings.Contains(padded, bad) {
			// Allow "INTO" only when it's not SELECT … INTO (already caught) —
			// "select * into new_table" contains " into ".
			if bad == " into " {
				if strings.Contains(padded, " into outfile") || strings.Contains(padded, " into dumpfile") ||
					strings.Contains(flat, "select") && strings.Contains(flat, " into ") {
					return "forbidden clause: INTO"
				}
				continue
			}
			return "forbidden clause:" + bad
		}
	}
	// Dangerous functions / session writes / SELECT wrappers that execute
	// arbitrary SQL. Matched on the function-name view, which spells out quoted
	// identifiers ("pg_sleep"(5)) and tolerates `name (` spacing.
	if fn := sideEffectCall(calls); fn != "" {
		return "forbidden function: " + fn
	}
	if strings.HasPrefix(flat, "set ") {
		return "SET not allowed"
	}
	if strings.HasPrefix(flat, "copy ") || strings.Contains(padded, " copy ") {
		return "COPY not allowed"
	}
	// CTE that embeds DML. EXPLAIN / DESC(RIBE) are included: PostgreSQL
	// EXPLAIN ANALYZE (MySQL: DESC ANALYZE) executes the statement it explains.
	if kw == "with" || kw == "select" || kw == "explain" || kw == "desc" || kw == "describe" {
		for _, w := range []string{"delete", "insert", "update", "drop", "truncate"} {
			if containsSQLKeyword(flat, w) {
				return "mutating statement: " + w
			}
		}
	}
	if forbiddenWriteLexed(flat, calls, kw) {
		// Re-check: ForbiddenWrite is broad; SHOW/DESC/VALUES may contain substrings.
		if kw == "show" || kw == "desc" || kw == "describe" || kw == "values" || kw == "table" || kw == "explain" {
			// still scan for explicit DML keywords as first CTE body etc.
			for _, w := range []string{" insert ", " update ", " delete ", " drop ", " alter ", " create ", " truncate ", " copy "} {
				if strings.Contains(padded, w) {
					return "write keyword"
				}
			}
		} else if kw == "select" || kw == "with" {
			for _, w := range []string{
				" insert ", " update ", " delete ", " drop ", " alter ", " create ",
				" truncate ", " replace ", " grant ", " revoke ",
				" into outfile", " into dumpfile", " load data",
			} {
				if strings.Contains(padded, w) {
					return "forbidden pattern"
				}
			}
		} else {
			return "write statement"
		}
	}
	return ""
}

func containsSQLKeyword(flat, kw string) bool {
	flat = strings.ToLower(flat)
	kw = strings.ToLower(kw)
	idx := 0
	for {
		i := strings.Index(flat[idx:], kw)
		if i < 0 {
			return false
		}
		i += idx
		beforeOK := i == 0 || !isIdentByte(flat[i-1])
		after := i + len(kw)
		afterOK := after >= len(flat) || !isIdentByte(flat[after])
		if beforeOK && afterOK {
			return true
		}
		idx = i + len(kw)
		if idx >= len(flat) {
			return false
		}
	}
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}
