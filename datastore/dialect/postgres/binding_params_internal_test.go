package postgres

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"reflect"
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
	eat := time.FixedZone("EAT", 3*60*60)
	now := time.Date(2026, 11, 29, 1, 30, 0, 123456789, eat)
	nowText := "2026-11-29 01:30:00.123456+03:00:00"
	str := "s"
	var nilPtr *ptrValuer
	cases := []struct {
		name  string
		args  []any
		typed bool
		want  []any
	}{
		{"basic types; time.Time as wall clock and offset", []any{nil, "s", int64(1), 1.5, true, now}, false,
			[]any{nil, "s", int64(1), 1.5, true, nowText}},
		{"*time.Time and time valuers", []any{&now, sql.NullTime{Time: now, Valid: true}, (*time.Time)(nil)}, false,
			[]any{nowText, nowText, (*time.Time)(nil)}},
		{"time beside a composite", []any{now, composite{}}, true, []any{nowText, composite{}}},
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

func TestTimeText(t *testing.T) {
	eat := time.FixedZone("EAT", 3*60*60)
	cases := []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 11, 29, 1, 30, 0, 0, eat), "2026-11-29 01:30:00+03:00:00"},
		{time.Date(2026, 11, 29, 1, 30, 0, 999, eat), "2026-11-29 01:30:00+03:00:00"},
		{time.Date(2026, 11, 29, 1, 30, 0, 120000000, eat), "2026-11-29 01:30:00.12+03:00:00"},
		{time.Date(2026, 2, 28, 20, 0, 0, 0, time.FixedZone("W", -(9*3600+30*60))), "2026-02-28 20:00:00-09:30:00"},
		{time.Date(1890, 6, 1, 0, 10, 5, 0, time.FixedZone("LMT", 2*3600+27*60+16)), "1890-06-01 00:10:05+02:27:16"},
		{time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), "0001-01-01 00:00:00+00:00:00"},
		{time.Date(12000, 1, 1, 2, 0, 0, 500000, eat), "12000-01-01 02:00:00.0005+03:00:00"},
		{time.Date(-43, 3, 15, 1, 0, 0, 0, eat), "0044-03-15 01:00:00+03:00:00 BC"},
		{time.Date(0, 12, 31, 23, 0, 0, 0, time.UTC), "0001-12-31 23:00:00+00:00:00 BC"},
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("s", -7)), "2026-01-01 00:00:00-00:00:07"},
	}
	pt := newParamTypes(pgtype.NewMap())
	for _, tc := range cases {
		require.Equal(t, tc.want, pt.timeText(tc.t), tc.t.String())
	}

	// Years 1..9999 agree with Go's own layout, which truncates the same way.
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		// Whole minutes: Go writes a negative offset under a minute as "+00:00:-07".
		zone := time.FixedZone("z", 60*(rng.IntN(2*14*60+1)-14*60))
		tm := time.Date(1+rng.IntN(9999), time.Month(1+rng.IntN(12)), 1+rng.IntN(28),
			rng.IntN(24), rng.IntN(60), rng.IntN(60), rng.IntN(1_000_000_000), zone)
		if tm.Year() < 1 || tm.Year() > 9999 {
			continue
		}
		require.Equal(t, tm.Format("2006-01-02 15:04:05.999999-07:00:00"), pt.timeText(tm))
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

// BenchmarkUntypedEncode measures what an untyped statement's arguments
// cost before they are sent: Frame's scan plus pgx's encoding.
func BenchmarkUntypedEncode(b *testing.B) {
	eat := time.FixedZone("EAT", 3*60*60)
	now := time.Date(2026, 11, 29, 1, 30, 0, 123456789, eat)
	in := []any{"id-1", "tenant", "partition", int64(7), now, now, true, "name"}
	pt := newParamTypes(pgtype.NewMap())
	args := make([]any, len(in))
	var eqb pgx.ExtendedQueryBuilder
	b.ReportAllocs()
	for b.Loop() {
		copy(args, in)
		_ = resolveUntypedParams(pt, args)
		if err := eqb.Build(pt.m, nil, args); err != nil {
			b.Fatal(err)
		}
	}
}
