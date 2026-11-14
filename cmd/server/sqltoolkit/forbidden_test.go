package sqltoolkit

import "testing"

func TestForbiddenWriteBlocksSleepAndCopy(t *testing.T) {
	if !ForbiddenWrite("SELECT pg_sleep(1)") {
		t.Fatal("pg_sleep must be forbidden")
	}
	if !ForbiddenWrite("COPY t TO STDOUT") {
		t.Fatal("COPY must be forbidden")
	}
	if !ForbiddenWrite("SELECT sleep(5)") {
		t.Fatal("sleep() must be forbidden")
	}
	if ForbiddenWrite("SELECT id FROM users WHERE id = 1") {
		t.Fatal("plain SELECT must be allowed")
	}
}

// MySQL /*!…*/ versioned comments are executable. Stripping them as ordinary
// block comments previously let SELECT-shaped writes past ForbiddenWrite (used
// by dashboard/datasource mysqlQueryReadOnly with no READ ONLY session).
func TestForbiddenWriteBlocksMySQLVersionedCommentWrites(t *testing.T) {
	cases := []string{
		`SELECT 1/*!50000 INTO OUTFILE '/tmp/x'*/`,
		`SELECT 'x' LIMIT 1/*!50000 INTO OUTFILE '/var/lib/mysql-files/exfil.csv'*/`,
		`SELECT * FROM t WHERE 1/*!50000 INTO DUMPFILE '/tmp/y'*/`,
		`SELECT /*!50000 SLEEP(5) */ 1`,
	}
	for _, sql := range cases {
		if !ForbiddenWrite(sql) {
			t.Fatalf("ForbiddenWrite must block MySQL versioned-comment write: %q", sql)
		}
	}
	// Ordinary (non-executable) hints stay comments and must not false-positive.
	if ForbiddenWrite("SELECT /* hint */ id FROM users") {
		t.Fatal("plain block comments must still be stripped")
	}
}

// PostgreSQL SELECT … INTO creates a table (CREATE TABLE AS). Dashboard /
// datasource panels historically gated with ForbiddenWrite only, which listed
// INTO OUTFILE/DUMPFILE but not bare INTO — so `… INTO steal LIMIT 1` ran as a
// "read-only" panel query. StrictReadOnly already rejected this shape.
func TestForbiddenWriteBlocksSelectInto(t *testing.T) {
	cases := []string{
		"SELECT * INTO new_table FROM users LIMIT 10",
		"SELECT * INTO limit_backup FROM users",
		"WITH x AS (SELECT * FROM users) SELECT * INTO steal FROM x LIMIT 1",
		"SELECT * INTO TEMPORARY steal FROM users LIMIT 5",
		"SELECT id INTO OUTFILE '/tmp/x' FROM users",
	}
	for _, sql := range cases {
		if !ForbiddenWrite(sql) {
			t.Fatalf("expected ForbiddenWrite to block %q", sql)
		}
	}
}

func TestForbiddenWriteBlocksMutatingSelectWrappers(t *testing.T) {
	cases := []string{
		"SELECT query_to_xml('DELETE FROM t', true, true, '')",
		"SELECT query_to_xml ('DROP TABLE t', true, true, '')",
		"SELECT pg_catalog.query_to_xml('DELETE FROM t',true,true,'')",
		"WITH x AS (SELECT query_to_xml('DELETE FROM u',true,true,'') AS v) SELECT * FROM x",
		"SELECT dblink_exec('dbname=postgres','DELETE FROM t')",
		"SELECT * FROM dblink('dbname=postgres','DELETE FROM t RETURNING 1') AS t(x int)",
		"SELECT setval('my_seq', 1)",
	}
	for _, sql := range cases {
		if !ForbiddenWrite(sql) {
			t.Fatalf("ForbiddenWrite must block mutating SELECT wrapper: %s", sql)
		}
	}
	if ForbiddenWrite("SELECT query_to_xml_report FROM reports") {
		t.Fatal("identifier containing query_to_xml must not be treated as a call")
	}
}
