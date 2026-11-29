package postgres

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

type stringValuer string

func (v stringValuer) Value() (driver.Value, error) { return "v:" + string(v), nil }

type bytesValuer string

func (v bytesValuer) Value() (driver.Value, error) { return []byte(v), nil }

type ptrValuer struct{ s string }

func (v *ptrValuer) Value() (driver.Value, error) { return v.s, nil }

type failingValuer struct{}

func (failingValuer) Value() (driver.Value, error) { return nil, errors.New("boom") }

type namedBytes []byte

func TestResolveUntypedParams(t *testing.T) {
	now := time.Now()
	var nilPtr *ptrValuer
	cases := []struct {
		name  string
		args  []any
		typed bool
		want  []any
	}{
		{"basic types", []any{nil, "s", int64(1), 1.5, true, now}, false,
			[]any{nil, "s", int64(1), 1.5, true, now}},
		{"[]byte", []any{"s", []byte("x")}, true, []any{"s", []byte("x")}},
		{"named []byte", []any{namedBytes("x")}, true, []any{namedBytes("x")}},
		{"json.RawMessage", []any{json.RawMessage(`{}`)}, true, []any{json.RawMessage(`{}`)}},
		{"valuer resolved once", []any{stringValuer("a"), &ptrValuer{"p"}}, false, []any{"v:a", "p"}},
		{"[]byte valuer keeps bytes, restores the others",
			[]any{stringValuer("a"), bytesValuer(`{"k":1}`)}, true,
			[]any{stringValuer("a"), []byte(`{"k":1}`)}},
		{"nil pointer valuer left to pgx", []any{nilPtr}, false, []any{nilPtr}},
		{"failing valuer left to pgx", []any{failingValuer{}}, false, []any{failingValuer{}}},
		{"pgx native valuer left to pgx", []any{pgtype.Text{String: "t", Valid: true}}, false,
			[]any{pgtype.Text{String: "t", Valid: true}}},
	}
	m := pgtype.NewMap()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]any(nil), tc.args...)
			require.Equal(t, tc.typed, resolveUntypedParams(m, args))
			require.Equal(t, tc.want, args)
		})
	}
}

func TestTypedNamedArgs(t *testing.T) {
	m := pgtype.NewMap()
	named := func(vals ...any) []driver.NamedValue {
		out := make([]driver.NamedValue, len(vals))
		for i, v := range vals {
			out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
		}
		return out
	}

	got := typedNamedArgs(m, pgx.QueryExecModeCacheDescribe, named("a", bytesValuer("{}")))
	require.Equal(t, []driver.NamedValue{
		{Value: pgx.QueryExecModeCacheDescribe},
		{Ordinal: 1, Value: "a"},
		{Ordinal: 2, Value: []byte("{}")},
	}, got)

	got = typedNamedArgs(m, pgx.QueryExecModeDescribeExec, named([]byte("{}")))
	require.Equal(t, pgx.QueryExecModeDescribeExec, got[0].Value, "no description cache")

	got = typedNamedArgs(m, pgx.QueryExecModeCacheDescribe, named(stringValuer("a")))
	require.Equal(t, named("v:a"), got, "untyped statements keep their arity")

	in := named(pgx.QueryExecModeSimpleProtocol, []byte("{}"))
	require.Equal(t, in, typedNamedArgs(m, pgx.QueryExecModeCacheDescribe, in), "caller's pgx options win")
	require.Empty(t, typedNamedArgs(m, pgx.QueryExecModeCacheDescribe, nil))
}

// BenchmarkResolveUntypedParams measures the per-statement argument scan
// on the untyped (exec / simple-protocol) path.
func BenchmarkResolveUntypedParams(b *testing.B) {
	m := pgtype.NewMap()
	now := time.Now()
	in := []any{"id-1", "tenant", "partition", int64(7), now, true, "name", stringValuer("a")}
	args := make([]any, len(in))
	b.ReportAllocs()
	for b.Loop() {
		copy(args, in)
		if resolveUntypedParams(m, args) {
			b.Fatal("unexpected typed")
		}
	}
}
