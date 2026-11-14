package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"

	"aiops-monitor/cmd/server/sqltoolkit"
)

const (
	sqlReadDefaultRows = 200
	sqlReadMaxRows     = 2000
)

// clampSQLReadLimit bounds dashboard/datasource SELECT result caps.
// The value is embedded as a numeric SQL literal (never user text).
//
// A request above the cap gets the cap (2000), not the default: asking for
// 5000 rows and silently receiving 200 looks like data loss to the caller.
func clampSQLReadLimit(limit int) int {
	if limit <= 0 {
		return sqlReadDefaultRows
	}
	if limit > sqlReadMaxRows {
		return sqlReadMaxRows
	}
	return limit
}

// datasourceReadSQL returns the statement the datasource / dashboard / SREyun
// helpers send: the user's SQL with the row cap appended as a trailing LIMIT
// when the statement has no outer LIMIT of its own (SHOW / DESC unchanged).
//
// The cap is appended rather than wrapping the statement in
// `SELECT * FROM (<sql>) AS _aiops_q LIMIT n`: the derived table failed on
// legitimate queries with duplicate output column names (MySQL 1060
// "Duplicate column name", PostgreSQL "column specified more than once"),
// broke PostgreSQL SHOW, and its `contains "limit"` test let a column such as
// limit_amount (or an inner subquery LIMIT) switch the cap off. The Go-side
// `len(rows) >= limit` break stays as the hard cap either way.
func datasourceReadSQL(sqlText string, limit int, postgres bool) string {
	d := sqltoolkit.DialectMySQL80
	if postgres {
		d = sqltoolkit.DialectPostgres
	}
	out, _ := sqltoolkit.ApplyRowLimitDialect(sqlText, limit, 0, d)
	return out
}

// readOnlySessionWarned remembers servers that rejected the read-only session
// statement, so the warning is logged once per server instead of per query.
var readOnlySessionWarned sync.Map

func warnReadOnlySessionUnsupported(driver string, c MySQLConnection, err error) {
	key := driver + "|" + c.Host + "|" + fmt.Sprint(c.Port)
	if _, loaded := readOnlySessionWarned.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	slog.Warn("sql read: server rejected the read-only session setting; relying on the statement gate only",
		"driver", driver, "host", c.Host, "port", c.Port, "err", err)
}

// pgEnterReadOnlySession makes every statement on conn run in a read-only
// transaction — the server-side backstop for datasource / dashboard / SREyun
// reads, matching what prepareSQLRead does for the SQL workbench. If the
// statement gate ever misses a data-modifying CTE, PostgreSQL itself refuses
// it ("cannot execute DELETE in a read-only transaction").
//
// A server that does not understand the setting (some PostgreSQL-compatible
// engines) keeps working on the statement gate alone; that is logged once.
func pgEnterReadOnlySession(ctx context.Context, conn *sql.Conn, c MySQLConnection) {
	if _, err := conn.ExecContext(ctx, "SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY"); err != nil {
		warnReadOnlySessionUnsupported("postgres", c, err)
	}
}

// mysqlEnterReadOnlySession is pgEnterReadOnlySession for MySQL / MariaDB, plus a
// second statement gate under the session's real sql_mode: NO_BACKSLASH_ESCAPES
// and ANSI_QUOTES move string boundaries, so a statement that passed the
// default-mode gate can still hide INTO OUTFILE / SLEEP from it on such a server.
func mysqlEnterReadOnlySession(ctx context.Context, conn *sql.Conn, c MySQLConnection, sqlText string) error {
	// A MySQL-compatible engine without sql_mode simply keeps the default-mode
	// gate; a broken connection fails the query below the same way.
	var mode sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode").Scan(&mode); err == nil && mode.Valid {
		if reason := sqltoolkit.StrictReadOnlyMySQLForSQLMode(sqlText, mode.String); reason != "" {
			return fmt.Errorf("仅允许只读查询：%s", reason)
		}
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION TRANSACTION READ ONLY"); err != nil {
		warnReadOnlySessionUnsupported("mysql", c, err)
	}
	return nil
}
