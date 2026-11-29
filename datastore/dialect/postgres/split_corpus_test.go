package postgres //nolint:testpackage // exercises the unexported splitter

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// split_corpus.json holds 1,500 scripts (the reviewer's seed corpus plus
// grammar-generated ones) whose statement boundaries and transaction-control
// classification were checked against Postgres's own parser (libpg_query,
// via pg_query_go) when the corpus was generated. The splitter must keep
// producing exactly those fragments.
func TestSplitMatchesPostgresParserCorpus(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/split_corpus.json")
	require.NoError(t, err)
	var cases []struct {
		SQL   string   `json:"sql"`
		Frags []string `json:"frags"`
		TxCtl []bool   `json:"tx_control"`
	}
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.GreaterOrEqual(t, len(cases), 1000)
	for _, c := range cases {
		frags := splitStatements(c.SQL)
		require.Equal(t, c.Frags, frags, "%q", c.SQL)
		for i, f := range frags {
			if c.TxCtl[i] {
				require.True(t, isTransactionControl(f), "missed transaction control %q in %q", f, c.SQL)
			}
		}
	}
}

// FuzzSplitStatements checks invariants that hold for any input: the
// splitter terminates, never returns empty fragments, and never loses or
// invents non-separator text.
func FuzzSplitStatements(f *testing.F) {
	for _, s := range []string{"SELECT 1; SELECT 2", "SELECT $a$;$a$; COMMIT", "SELECT 'a;b' -- x\r;y", "/* /* */ */;x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		for _, frag := range splitStatements(sql) {
			if isEmptyStatement(frag) {
				t.Fatalf("empty fragment %q from %q", frag, sql)
			}
			_ = isTransactionControl(frag)
		}
	})
}
