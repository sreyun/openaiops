package sqltoolkit

import (
	"regexp"
	"strings"
	"unicode"
)

// StripCommentsAndStrings replaces string/comment contents with spaces (rune-count
// preserving for position-insensitive scans). Used by the audit / optimize /
// row-limit heuristics, FirstKeyword and the dialect-neutral ForbiddenWrite.
//
// The engine-specific read-only gates (StrictReadOnlyMySQL / StrictReadOnlyPostgres)
// do not rely on these rules alone: they lex with that engine's own comment and
// string rules (see lexMode), because any disagreement about where a literal ends
// lets executable text hide inside it.
//
// MySQL executable versioned comments (`/*! … */` / `/*!NNNNN … */`) keep their
// body: the server runs that text, so blanking it would hide INTO OUTFILE / SLEEP
// / FOR UPDATE from every denylist that scans the stripped form.
func StripCommentsAndStrings(sql string) string {
	return lexSQL(sql, legacyLex).code
}

func compactSpaces(s string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

var mysqlKeywords = map[string]bool{
	"select": true, "from": true, "where": true, "and": true, "or": true, "not": true,
	"insert": true, "into": true, "values": true, "update": true, "set": true, "delete": true,
	"join": true, "inner": true, "left": true, "right": true, "outer": true, "cross": true,
	"on": true, "as": true, "group": true, "by": true, "order": true, "having": true,
	"limit": true, "offset": true, "union": true, "all": true, "distinct": true,
	"case": true, "when": true, "then": true, "else": true, "end": true,
	"create": true, "table": true, "index": true, "drop": true, "alter": true,
	"explain": true, "with": true, "recursive": true, "using": true, "exists": true,
	"in": true, "is": true, "null": true, "like": true, "between": true, "asc": true, "desc": true,
	"force": true, "use": true, "ignore": true, "key": true, "for": true, "share": true,
	"lock": true, "mode": true, "partition": true, "over": true, "partitioned": true,
	"row_number": true, "rank": true, "dense_rank": true, "window": true,
}

func isKeyword(w string) bool {
	return mysqlKeywords[strings.ToLower(w)]
}

// FirstKeyword returns the first SQL keyword ignoring leading comments/whitespace.
func FirstKeyword(sql string) string {
	s := strings.TrimSpace(StripCommentsAndStrings(sql))
	s = compactSpaces(s)
	if s == "" {
		return ""
	}
	parts := strings.Fields(s)
	if len(parts) == 0 {
		return ""
	}
	return strings.ToLower(parts[0])
}

// IsReadOnlyQuery reports whether sql is a SELECT/WITH/EXPLAIN (single statement).
func IsReadOnlyQuery(sql string) bool {
	if strings.Contains(sql, ";") {
		// allow trailing semicolon only
		trimmed := strings.TrimSpace(sql)
		if strings.Count(trimmed, ";") > 1 || !strings.HasSuffix(trimmed, ";") {
			return false
		}
		trimmed = strings.TrimSuffix(trimmed, ";")
		sql = trimmed
	}
	kw := FirstKeyword(sql)
	switch kw {
	case "select", "with", "explain", "show", "desc", "describe", "values", "table":
		return true
	default:
		return false
	}
}

// forbiddenWritePatterns are matched against " " + flattened code + " ".
var forbiddenWritePatterns = []string{
	" insert ", " update ", " delete ", " drop ", " alter ", " create ",
	" truncate ", " replace ", " grant ", " revoke ", " rename ",
	// Bare " into " catches PostgreSQL `SELECT … INTO new_table` (CREATE TABLE AS)
	// and MySQL `SELECT … INTO @var`. OUTFILE/DUMPFILE are listed too for clarity;
	// they are already matched by the bare form.
	" into ", " into outfile", " into dumpfile", " load data", " call ",
	" lock tables", " unlock tables", " set global", " set @@",
	" copy ", " \\copy ", " execute ", " prepare ", " deallocate ",
	" do ", " listen ", " notify ", " vacuum ", " reindex ",
}

// ForbiddenWrite reports DDL/DML/file ops that must never hit the connection.
//
// It is dialect-neutral (legacy lexing rules). Engine-specific gates use
// StrictReadOnlyMySQL / StrictReadOnlyPostgres, which lex with the engine's rules.
func ForbiddenWrite(sql string) bool {
	lx := lexSQL(sql, legacyLex)
	if lx.ambiguous {
		// An executable comment whose end the server may place elsewhere.
		return true
	}
	flat := strings.ToLower(compactSpaces(lx.code))
	return forbiddenWriteLexed(flat, strings.ToLower(compactSpaces(lx.calls)), firstWord(flat))
}

// forbiddenWriteLexed is ForbiddenWrite over already-lexed text: flat is the
// lower-cased, space-compacted code view, calls the matching function-name view
// and kw its first word.
func forbiddenWriteLexed(flat, calls, kw string) bool {
	padded := " " + flat + " "
	for _, b := range forbiddenWritePatterns {
		if strings.Contains(padded, b) {
			return true
		}
	}
	// SELECT-shaped calls that still execute arbitrary SQL / mutate state / block.
	if sideEffectCall(calls) != "" {
		return true
	}
	switch kw {
	case "insert", "update", "delete", "drop", "alter", "create", "truncate", "replace", "grant", "revoke", "call", "load",
		"copy", "execute", "prepare", "do", "vacuum", "reindex":
		return true
	}
	return false
}

// mutatingSelectFuncs look like read-only SELECT calls but execute attacker-chosen
// SQL, mutate server/session state, kill sessions, block, or touch server files.
// A read-only transaction does not stop most of these (dblink runs on its own
// connection, pg_terminate_backend / pg_sleep / advisory locks are not writes),
// so they are rejected by name. Used by ForbiddenWrite and StrictReadOnly*.
var mutatingSelectFuncs = []string{
	// PostgreSQL: run the query text argument / mutate state.
	"setval", "set_config",
	"lo_import", "lo_export", "lo_unlink", "lo_create", "lo_creat", "lo_put", "lo_from_bytea", "lowrite", "lo_truncate",
	// PostgreSQL: other sessions / server state.
	"pg_terminate_backend", "pg_cancel_backend", "pg_reload_conf", "pg_rotate_logfile",
	"pg_switch_wal", "pg_switch_xlog", "pg_promote", "pg_create_restore_point",
	"pg_wal_replay_pause", "pg_wal_replay_resume", "pg_notify", "pg_stat_statements_reset",
	"pg_create_physical_replication_slot", "pg_create_logical_replication_slot",
	"pg_drop_replication_slot", "pg_replication_slot_advance", "pg_copy_physical_replication_slot",
	"pg_copy_logical_replication_slot", "pg_logical_emit_message",
	// PostgreSQL: server file contents / writes (the MySQL load_file counterpart).
	// Directory listings (pg_ls_dir, pg_ls_waldir, pg_stat_file) stay allowed:
	// monitoring panels count WAL files with them.
	"pg_read_file", "pg_read_binary_file", "pg_file_write", "pg_file_rename", "pg_file_unlink",
	// MySQL / MariaDB: sleep / lock / wait / file access / command-execution UDFs.
	"sleep", "benchmark", "get_lock", "load_file",
	"master_pos_wait", "source_pos_wait", "wait_for_executed_gtid_set", "wait_until_sql_thread_after_gtids",
	"sys_exec", "sys_eval",
}

// mutatingSelectFuncPrefixes block whole families by name prefix: every dblink_*
// call (dblink, dblink_exec, dblink_send_query / dblink_get_result, dblink_open /
// dblink_fetch …) reaches a separate connection, query_to_xml* runs its argument,
// pg_sleep* sleeps, advisory locks block, pg_stat_reset* wipes statistics.
var mutatingSelectFuncPrefixes = []string{
	"dblink", "query_to_xml", "pg_sleep", "pg_advisory_", "pg_try_advisory_",
	"pg_stat_reset", "pg_logical_slot_", "pg_replication_origin_",
}

// sideEffectCall returns the denylisted function called in calls (the lower-cased,
// space-compacted function-name view), or "".
func sideEffectCall(calls string) string {
	for _, fn := range mutatingSelectFuncs {
		if containsFuncCall(calls, fn) {
			return fn
		}
	}
	for _, p := range mutatingSelectFuncPrefixes {
		if containsFuncCallPrefix(calls, p) {
			return p + "*"
		}
	}
	return ""
}

// containsFuncCall reports whether flat (already lowercased / comment-stripped /
// space-compacted) contains a call to funcName, allowing an optional schema
// qualifier and optional whitespace before '('.
func containsFuncCall(flat, funcName string) bool {
	return findFuncCall(flat, strings.ToLower(funcName), false)
}

// containsFuncCallPrefix is containsFuncCall for any function whose name starts
// with prefix.
func containsFuncCallPrefix(flat, prefix string) bool {
	return findFuncCall(flat, strings.ToLower(prefix), true)
}

func findFuncCall(flat, name string, prefix bool) bool {
	flat = strings.ToLower(flat)
	idx := 0
	for idx < len(flat) {
		i := strings.Index(flat[idx:], name)
		if i < 0 {
			return false
		}
		i += idx
		idx = i + len(name)
		// Allow schema.func; reject identifier prefixes (my_query_to_xml).
		if i > 0 && isIdentByte(flat[i-1]) {
			continue
		}
		after := i + len(name)
		if prefix {
			for after < len(flat) && (isIdentByte(flat[after]) || flat[after] == '$') {
				after++
			}
		}
		for after < len(flat) && flat[after] == ' ' {
			after++
		}
		if after < len(flat) && flat[after] == '(' {
			return true
		}
	}
	return false
}

// IsAllowedIndexDDL reports whether sql is a single, narrowly-scoped index DDL
// (CREATE [UNIQUE] INDEX / ALTER TABLE … ADD [UNIQUE] INDEX|KEY). Used by the
// controlled exec-ddl API — everything else (DROP, DML, CREATE TABLE, …) is rejected.
func IsAllowedIndexDDL(sql string) bool {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return false
	}
	// Single statement only (allow one trailing semicolon).
	if strings.Count(trimmed, ";") > 1 || (strings.Contains(trimmed, ";") && !strings.HasSuffix(trimmed, ";")) {
		return false
	}
	trimmed = strings.TrimSuffix(trimmed, ";")
	s := strings.ToLower(compactSpaces(StripCommentsAndStrings(trimmed)))
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, ";") {
		return false
	}
	// Hard reject destructive / unrelated keywords even if somehow nested.
	for _, bad := range []string{
		" drop ", " truncate ", " delete ", " insert ", " update ", " grant ", " revoke ",
		" create table", " create database", " create view", " create procedure", " create function",
		" create trigger", " create event", " rename ", " into outfile", " load data", " call ",
		" add column", " modify column", " change column", " partition ", " disable keys", " enable keys",
		" add constraint", " add foreign", " add primary", " add fulltext", " add spatial",
	} {
		if strings.Contains(" "+s+" ", bad) || strings.HasPrefix(s, strings.TrimSpace(bad)) {
			return false
		}
	}
	// Reject multi-clause ALTER (e.g. ADD INDEX …, ADD COLUMN …).
	if strings.HasPrefix(s, "alter ") && strings.Contains(s, ",") {
		return false
	}
	// Full-statement match — prefix-only regex previously allowed trailing clauses.
	// Identifiers: letters/digits/_/$/dot; optional MySQL-style `quoted` names.
	ident := `[a-z0-9_$.]+|` + "`" + `[a-z0-9_$.]+` + "`"
	reCreate := regexp.MustCompile(`^create\s+(unique\s+)?index\s+(?:` + ident + `)\s+on\s+(?:` + ident + `)\s*\([^)]+\)$`)
	reAlter := regexp.MustCompile(`^alter\s+table\s+(?:` + ident + `)\s+add\s+(unique\s+)?(index|key)\s+(?:` + ident + `)\s*\([^)]+\)$`)
	return reCreate.MatchString(s) || reAlter.MatchString(s)
}
