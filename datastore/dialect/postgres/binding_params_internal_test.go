package postgres

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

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

type namedStrings []string

type status string

type composite struct {
	A string
	N *composite
}

// mapValuer is a driver.Valuer returning a value that is not a
// driver.Value (pgx accepts it).
type mapValuer struct{}

func (mapValuer) Value() (driver.Value, error) { return map[string]any{"k": 1}, nil }

func TestResolveUntypedParams(t *testing.T) {
	now := time.Now()
	str := "s"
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
		{"[]byte valuer: every valuer resolved once",
			[]any{stringValuer("a"), bytesValuer(`{"k":1}`)}, true,
			[]any{"v:a", []byte(`{"k":1}`)}},
		{"nil pointer valuer left to pgx", []any{nilPtr}, false, []any{nilPtr}},
		{"failing valuer left to pgx", []any{failingValuer{}}, false, []any{failingValuer{}}},
		{"pgx native valuer left to pgx", []any{pgtype.Text{String: "t", Valid: true}}, false,
			[]any{pgtype.Text{String: "t", Valid: true}}},
		{"pointers, named and basic slice types", []any{
			&str, status("s"), []string{"a"}, &[]string{"b"}, []int64{1}, []bool{true}, time.Second,
		}, false, nil},
		{"struct", []any{"s", composite{A: "a"}}, true, nil},
		{"pointer to struct", []any{&composite{N: &composite{}}}, true, nil},
		{"nil pointer, map and slice are NULL", []any{(*composite)(nil), map[string]any(nil), []any(nil)}, false, nil},
		{"nil and non-nil of one type", []any{(*composite)(nil), &composite{}}, true, nil},
		{"map", []any{map[string]any{"k": 1}}, true, nil},
		{"map of strings", []any{map[string]string{"k": "v"}}, true, nil},
		{"pointer to map", []any{&map[string]any{}}, true, nil},
		{"slice of structs", []any{[]composite{{A: "a"}}}, true, nil},
		{"slice of struct pointers", []any{[]*composite{nil}}, true, nil},
		{"[]any", []any{[]any{1, "x"}}, true, nil},
		{"named string slice", []any{namedStrings{"a"}}, true, nil},
		{"nested slice", []any{[][]string{{"a"}}}, true, nil},
		{"array", []any{[2]int{1, 2}}, true, nil},
		{"valuer returning a map", []any{mapValuer{}}, true, []any{map[string]any{"k": 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pt := newParamTypes(pgtype.NewMap())
			for range 2 { // classified, then served from the cache
				args := append([]any(nil), tc.args...)
				require.Equal(t, tc.typed, resolveUntypedParams(pt, args))
				want := tc.want
				if want == nil {
					want = tc.args
				}
				require.Equal(t, want, args)
			}
		})
	}
}

// The type cache is bounded; types past the bound are still classified.
func TestParamTypesCacheBound(t *testing.T) {
	pt := newParamTypes(pgtype.NewMap())
	for i := range maxParamTypes {
		pt.needs[reflect.ArrayOf(i+1, reflect.TypeFor[int]())] = true
	}
	require.True(t, pt.needsType(composite{}))
	require.False(t, pt.needsType(status("s")))
	require.Len(t, pt.needs, maxParamTypes)
}

// BenchmarkResolveUntypedParams measures the per-statement argument scan
// on the untyped (exec / simple-protocol) path.
func BenchmarkResolveUntypedParams(b *testing.B) {
	now := time.Now()
	name := "n"
	cases := []struct {
		name  string
		args  []any
		typed bool
	}{
		{"primitives", []any{"id-1", "tenant", "partition", int64(7), now, true, "name", stringValuer("a")}, false},
		{"pointers and named types", []any{"id-1", &name, status("s"), []string{"a"}, &now, int64(7)}, false},
		{"composite", []any{"id-1", composite{A: "a"}, map[string]any{"k": 1}, int64(7)}, true},
	}
	for _, bc := range cases {
		b.Run(bc.name, func(b *testing.B) {
			pt := newParamTypes(pgtype.NewMap())
			args := make([]any, len(bc.args))
			b.ReportAllocs()
			for b.Loop() {
				copy(args, bc.args)
				if resolveUntypedParams(pt, args) != bc.typed {
					b.Fatal("unexpected classification")
				}
			}
		})
	}
}
