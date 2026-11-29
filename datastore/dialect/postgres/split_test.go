package postgres //nolint:testpackage // exercises the unexported splitter

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitStatements(t *testing.T) {
	t.Parallel()
	cases := []struct {
		sql  string
		want []string
	}{
		{"SELECT 1", []string{"SELECT 1"}},
		{"SELECT 1; SELECT 2;", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a;b'; SELECT 2", []string{"SELECT 'a;b'", "SELECT 2"}},
		{"SELECT 'it''s;'; SELECT 2", []string{"SELECT 'it''s;'", "SELECT 2"}},
		{`SELECT E'a\';b'; SELECT 2`, []string{`SELECT E'a\';b'`, "SELECT 2"}},
		{`SELECT "x;y" FROM t; SELECT 2`, []string{`SELECT "x;y" FROM t`, "SELECT 2"}},
		{"SELECT $$a;b$$; SELECT $tag$ ; $$ ; $tag$; SELECT 3",
			[]string{"SELECT $$a;b$$", "SELECT $tag$ ; $$ ; $tag$", "SELECT 3"}},
		{"SELECT $1::int; SELECT 2", []string{"SELECT $1::int", "SELECT 2"}},
		{"SELECT 1 -- c;\n; SELECT 2", []string{"SELECT 1 -- c;", "SELECT 2"}},
		{"SELECT /* a; /* b; */ c; */ 1; SELECT 2", []string{"SELECT /* a; /* b; */ c; */ 1", "SELECT 2"}},
		{";;  ;", nil},
		{"UPDATE t SET a = a; -- done", []string{"UPDATE t SET a = a"}},
		{"UPDATE t SET a = a; /* done */", []string{"UPDATE t SET a = a"}},
		{"SELECT 1 --c\r; SELECT 2", []string{"SELECT 1 --c", "SELECT 2"}},
		{"SELECT 1 AS é$x$ --$x$; DELETE FROM t\n", []string{"SELECT 1 AS é$x$ --$x$; DELETE FROM t"}},
		{"SELECT 1 AS a$$$ --$$; DELETE FROM t\n", []string{"SELECT 1 AS a$$$ --$$; DELETE FROM t"}},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, splitStatements(tc.sql), tc.sql)
	}
}

func TestIsTransactionControl(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"COMMIT", "commit and chain", " /* x */ END", "ROLLBACK TO sp", "begin",
		"START TRANSACTION", "SAVEPOINT a", "RELEASE a", "ABORT", "PREPARE TRANSACTION 'x'", "COMMIT PREPARED 'x'"} {
		require.True(t, isTransactionControl(s), s)
	}
	for _, s := range []string{"SELECT 1", "UPDATE t SET commit = 1", "PREPARE p AS SELECT 1", "-- COMMIT\nSELECT 1",
		"WITH x AS (SELECT 1) SELECT * FROM x"} {
		require.False(t, isTransactionControl(s), s)
	}
}

func TestPersistsSessionData(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"DECLARE c CURSOR WITH HOLD FOR SELECT * FROM t",
		"declare c binary insensitive no scroll cursor with hold for select 1",
		"CREATE TEMP TABLE t (x int)",
		"CREATE TEMPORARY TABLE t AS SELECT * FROM r",
		"create local temp table t (x int)",
		"CREATE GLOBAL TEMPORARY TABLE IF NOT EXISTS t (x int) ON COMMIT PRESERVE ROWS",
		"/* c */ CREATE TEMP TABLE t AS SELECT 'ON COMMIT DROP' AS x",
		"CREATE TEMP TABLE t (x int) /* ON COMMIT DROP */",
		"SELECT * INTO TEMP t FROM r",
		"SELECT a, b INTO TEMPORARY TABLE t FROM r",
		"select * into local temp t from r",
		"WITH x AS (SELECT 1) SELECT * INTO TEMP t FROM x",
		"(SELECT * INTO TEMP t FROM r)",
		"EXPLAIN ANALYZE CREATE TEMP TABLE t AS SELECT * FROM r",
		"EXPLAIN (ANALYZE, BUFFERS) SELECT * INTO TEMP t FROM r",
		"PREPARE p AS SELECT * INTO TEMP t FROM r",
		"EXPLAIN CREATE TEMP TABLE t AS SELECT * FROM r", // refused even without ANALYZE (conservative)
		"PREPARE p (int) AS SELECT * INTO TEMP t FROM r WHERE id = $1",
	} {
		require.True(t, persistsSessionData(s), s)
	}
	for _, s := range []string{
		"SELECT 1",
		"DECLARE c CURSOR FOR SELECT 1",
		"DECLARE c CURSOR WITHOUT HOLD FOR SELECT 1",
		"DECLARE c CURSOR FOR SELECT 'WITH HOLD'",
		"DECLARE c CURSOR FOR SELECT * FROM t WITH HOLD", // after FOR: part of the query (syntax error in Postgres)
		"CREATE TABLE t (x int)",
		"CREATE TEMP TABLE t (x int) ON COMMIT DROP",
		"CREATE TEMPORARY TABLE t ON COMMIT DROP AS SELECT * FROM r",
		"CREATE TEMP TABLE t (x int) ON COMMIT DELETE ROWS",
		"CREATE TEMP VIEW v AS SELECT * FROM r",
		"CREATE TEMP SEQUENCE s",
		"SELECT * INTO t FROM r",
		"INSERT INTO temp VALUES (1)",
		"WITH x AS (SELECT 1) INSERT INTO temp SELECT * FROM x",
		"SELECT 'INTO TEMP' FROM r",
		`SELECT "into" , temp FROM r`,
		"SELECT * FROM r WHERE id IN (SELECT id FROM temp)",
		"-- CREATE TEMP TABLE t (x int)\nSELECT 1",
	} {
		require.False(t, persistsSessionData(s), s)
	}
}
