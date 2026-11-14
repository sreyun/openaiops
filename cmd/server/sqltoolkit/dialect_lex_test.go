package sqltoolkit

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// The lexer must never panic and must keep one output rune per input rune in
// both views, for any input and every mode (offset-insensitive scans rely on it).
func TestLexSQLInvariants(t *testing.T) {
	modes := []lexMode{legacyLex, mysqlDefaultLex, mysqlLexForSQLMode("NO_BACKSLASH_ESCAPES,ANSI_QUOTES"), pgStandardLex, pgLegacyLex}
	alphabet := []rune("ab$1_ \n\t'\"`\\-#/*!+M;()eEuU&é")
	rng := rand.New(rand.NewSource(1))
	inputs := []string{"", "'", "\"", "`", "$", "$$", "$a$", "/*", "/*!", "/*M!", "/*+", "--", "#", "\\", "E'", "U&\"", "/*!50000 '*/' */"}
	for n := 0; n < 3000; n++ {
		b := make([]rune, rng.Intn(24))
		for k := range b {
			b[k] = alphabet[rng.Intn(len(alphabet))]
		}
		inputs = append(inputs, string(b))
	}
	for _, in := range inputs {
		want := utf8.RuneCountInString(in)
		for _, m := range modes {
			out := lexSQL(in, m)
			if got := utf8.RuneCountInString(out.code); got != want {
				t.Fatalf("mode %+v: code rune count %d != %d for %q -> %q", m, got, want, in, out.code)
			}
			if got := utf8.RuneCountInString(out.calls); got != want {
				t.Fatalf("mode %+v: calls rune count %d != %d for %q -> %q", m, got, want, in, out.calls)
			}
		}
	}
}

// PostgreSQL lexes literals and comments differently from MySQL. Each case below
// hid a data-modifying CTE (or a side-effect call) from a MySQL-flavoured
// stripper, so StrictReadOnlyPostgres allowed it while PostgreSQL executed it.
func TestStrictReadOnlyPostgresRejectsLexerDesync(t *testing.T) {
	cases := []string{
		// standard_conforming_strings=on: '\' is a complete string, the backslash
		// does not escape the closing quote.
		`WITH a AS (SELECT 'x\' AS v), b AS (DELETE FROM t RETURNING 1) SELECT * FROM a, b LIMIT 1 -- '`,
		`WITH a AS (SELECT '\' AS v), b AS (UPDATE t SET c = 1 RETURNING 1) SELECT * FROM a, b -- '`,
		// standard_conforming_strings=off: '\'' is a one-quote string.
		`WITH a AS (SELECT 'x\'' AS v), b AS (DELETE FROM t RETURNING 1) SELECT * FROM a, b -- '`,
		// Dollar-quoted constant containing a quote.
		`WITH a AS (SELECT $$'$$ AS v), b AS (DELETE FROM t RETURNING 1) SELECT * FROM a, b -- '`,
		`WITH a AS (SELECT $q$'$q$ AS v), b AS (INSERT INTO t VALUES (1) RETURNING 1) SELECT * FROM a, b -- '`,
		// '#' is XOR in PostgreSQL, not a comment.
		`WITH a AS (SELECT 1 # 1 AS limit_x), b AS (DELETE FROM t RETURNING 1) SELECT * FROM a, b`,
		// Block comments nest in PostgreSQL.
		`WITH a AS (SELECT 1 /* /* */ ' */ AS v), b AS (DELETE FROM t RETURNING 1) SELECT * FROM a, b -- '`,
		// Quoted function names resolve to the same function.
		`SELECT "dblink_exec"('dbname=postgres', 'DELETE FROM t')`,
		`SELECT "pg_sleep"(10)`,
		`SELECT pg_catalog."pg_sleep"(10)`,
		`SELECT "PG_SLEEP" (10)`,
		// U&"…" escapes can spell any function name.
		`SELECT U&"\0070g_sleep"(10)`,
		`SELECT u&"d\0062link_exec"('x', 'DELETE FROM t')`,
		// EXPLAIN ANALYZE executes the explained statement.
		`EXPLAIN ANALYZE WITH x AS (DELETE FROM t RETURNING 1) SELECT * FROM x`,
		`EXPLAIN (ANALYZE) WITH x AS (UPDATE t SET a = 1 RETURNING 1) SELECT * FROM x`,
	}
	for _, q := range cases {
		if reason := StrictReadOnlyPostgres(q); reason == "" {
			t.Errorf("StrictReadOnlyPostgres must reject %q", q)
		}
	}
}

// Legitimate PostgreSQL queries must keep passing.
func TestStrictReadOnlyPostgresAllowsDialectLiterals(t *testing.T) {
	cases := []string{
		`SELECT E'it\'s' AS v`,
		`SELECT 'C:\' AS path`,
		`SELECT $$it's$$ AS v`,
		`SELECT $tag$ DELETE FROM t $tag$ AS v`,
		`SELECT 5 # 3 AS x`,
		`SELECT "update", "delete", "insert" FROM perms`,
		`SELECT a$b, $1 FROM t`,
		"SELECT 1 -- comment with 'quote",
		`SELECT /* outer /* inner */ still a comment: DELETE FROM t */ 1`,
		`SELECT pg_backend_pid(), now()`,
		`SELECT pid, state FROM pg_stat_activity WHERE state <> 'idle'`,
		`SELECT dblink_status FROM jobs`,
		`SELECT U&'d\0061t\+000061' AS v`,
		`SELECT "my_table"."id" FROM "my_table"`,
		`SELECT count(*) FROM pg_ls_dir('pg_wal') AS f`,
		`EXPLAIN SELECT * FROM users WHERE note <> 'delete me'`,
	}
	for _, q := range cases {
		if reason := StrictReadOnlyPostgres(q); reason != "" {
			t.Errorf("StrictReadOnlyPostgres must allow %q, got %q", q, reason)
		}
	}
}

// MySQL: "--" is a comment only before whitespace/control/end; "…" is a string
// with backslash escapes; executable comments must end where both readings
// (executed / discarded) end.
func TestStrictReadOnlyMySQLRejectsLexerDesync(t *testing.T) {
	cases := []string{
		`SELECT 1--1 INTO OUTFILE '/tmp/x'`,
		`SELECT 1--1, SLEEP(5)`,
		"SELECT 1--1\n, BENCHMARK(100000000, MD5('a'))",
		`SELECT 1--1 FROM t FOR UPDATE`,
		`SELECT "\"", 1 INTO OUTFILE '/tmp/x' -- "`,
		`SELECT /*!50000 '*/' */ AS a INTO OUTFILE '/tmp/x'`,
		`SELECT 1 /*!99999 ' */, SLEEP(5) -- '`,
		`SELECT 1 /*M!100000 ' */, SLEEP(5) -- '`,
		`SELECT 1 /*!50000 /* x */ ' */, SLEEP(5) -- '`,
		"SELECT 1 /*!50000 # */, SLEEP(5) -- \n */",
		"SELECT /*+ BKA(`*/`) */ 1 INTO OUTFILE '/tmp/x'",
		`SELECT 1 /*!50000 SLEEP(5)`,
		"SELECT `sleep`(5)",
		`SELECT SLEEP (5)`,
		`SELECT SLEEP/**/(5)`,
	}
	for _, q := range cases {
		if reason := StrictReadOnlyMySQL(q); reason == "" {
			t.Errorf("StrictReadOnlyMySQL must reject %q", q)
		}
	}
}

func TestStrictReadOnlyMySQLAllowsDialectLiterals(t *testing.T) {
	cases := []string{
		`SELECT 1 -- comment INTO OUTFILE '/tmp/x'`,
		"SELECT 1 --\tcomment",
		`SELECT 1 --`,
		`SELECT 1 # comment: DELETE FROM t`,
		`SELECT 'it\'s an update' AS msg, 'y' AS x`,
		`SELECT "it\"s an update" AS msg`,
		`SELECT /*+ MAX_EXECUTION_TIME(1000) */ id FROM t`,
		"SELECT /*+ INDEX(`t` `idx_a`) */ id FROM t",
		`SELECT /*!40001 SQL_NO_CACHE */ id FROM t`,
		"SELECT `update`, `delete` FROM perms",
		`SELECT 5--3 AS eight`,
	}
	for _, q := range cases {
		if reason := StrictReadOnlyMySQL(q); reason != "" {
			t.Errorf("StrictReadOnlyMySQL must allow %q, got %q", q, reason)
		}
	}
}

// NO_BACKSLASH_ESCAPES / ANSI_QUOTES move MySQL string boundaries; the runtime
// re-gate uses the session's sql_mode.
func TestStrictReadOnlyMySQLForSQLMode(t *testing.T) {
	noBackslash := `SELECT 'x\', 1 INTO OUTFILE '/tmp/x' -- '`
	if r := StrictReadOnlyMySQL(noBackslash); r != "" {
		t.Fatalf("default sql_mode: the INTO is inside a string, got %q", r)
	}
	if r := StrictReadOnlyMySQLForSQLMode(noBackslash, "STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES"); r == "" {
		t.Fatalf("NO_BACKSLASH_ESCAPES must reject %q", noBackslash)
	}
	ansi := `SELECT "\", 1 INTO OUTFILE '/tmp/x' -- "`
	if r := StrictReadOnlyMySQL(ansi); r != "" {
		t.Fatalf("default sql_mode: the INTO is inside a string, got %q", r)
	}
	for _, mode := range []string{"ANSI_QUOTES", "REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY,ANSI"} {
		if r := StrictReadOnlyMySQLForSQLMode(ansi, mode); r == "" {
			t.Fatalf("%s must reject %q", mode, ansi)
		}
	}
	if r := StrictReadOnlyMySQLForSQLMode(`SELECT "col" FROM t`, "ANSI_QUOTES"); r != "" {
		t.Fatalf("ANSI_QUOTES identifier must be allowed, got %q", r)
	}
}

// Side-effect functions a read-only transaction does not stop.
func TestStrictReadOnlyRejectsSideEffectFunctions(t *testing.T) {
	pg := []string{
		`SELECT dblink_connect('c', 'dbname=postgres'), dblink_send_query('c', 'DELETE FROM t')`,
		`SELECT * FROM dblink_get_result('c') AS t(x int)`,
		`SELECT dblink_open('c', 'cur', 'SELECT 1')`,
		`SELECT * FROM dblink_fetch('c', 'cur', 10) AS t(x int)`,
		`SELECT pg_terminate_backend(123)`,
		`SELECT pg_cancel_backend(pid) FROM pg_stat_activity`,
		`SELECT lo_unlink(16400)`,
		`SELECT query_to_xml_and_xmlschema('DELETE FROM t', true, true, '')`,
		`SELECT query_to_xmlschema('DELETE FROM t', true, true, '')`,
		`SELECT pg_sleep_for('5 minutes')`,
		`SELECT pg_sleep_until('tomorrow')`,
		`SELECT pg_sleep (5)`,
		`SELECT set_config ('default_transaction_read_only', 'off', false)`,
		`SELECT pg_advisory_lock(1)`,
		`SELECT pg_reload_conf()`,
		`SELECT pg_read_file('/etc/passwd')`,
		`SELECT pg_stat_reset()`,
	}
	for _, q := range pg {
		if reason := StrictReadOnlyPostgres(q); reason == "" {
			t.Errorf("StrictReadOnlyPostgres must reject %q", q)
		}
		if !ForbiddenWrite(q) {
			t.Errorf("ForbiddenWrite must block %q", q)
		}
	}
	my := []string{
		`SELECT sleep (5)`,
		`SELECT MASTER_POS_WAIT('bin.000001', 4)`,
		`SELECT sys_exec('id')`,
	}
	for _, q := range my {
		if reason := StrictReadOnlyMySQL(q); reason == "" {
			t.Errorf("StrictReadOnlyMySQL must reject %q", q)
		}
	}
}

// The dialect-neutral stripper keeps the historical shape for heuristics, but an
// executable comment whose end is ambiguous is treated as forbidden.
func TestForbiddenWriteAmbiguousExecutableComment(t *testing.T) {
	if !ForbiddenWrite(`SELECT /*!50000 '*/' */ AS a INTO OUTFILE '/tmp/x'`) {
		t.Fatal("ForbiddenWrite must block a quote inside an executable comment")
	}
	if got := StripCommentsAndStrings("SELECT 'a' -- c\nFROM t"); got != "SELECT"+strings.Repeat(" ", 9)+"\nFROM t" {
		t.Fatalf("StripCommentsAndStrings changed shape: %q", got)
	}
	if got := StripCommentsAndStrings("SELECT `a`, \"b\" /* c */"); got != "SELECT  x ,  x         " {
		t.Fatalf("StripCommentsAndStrings changed shape: %q", got)
	}
	if strings.Contains(StripCommentsAndStrings(`SELECT 1/*!50000 INTO OUTFILE '/tmp/x'*/`), "/tmp/x") {
		t.Fatal("strings inside an executable comment body must be blanked")
	}
}
