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
