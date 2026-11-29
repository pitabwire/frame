package postgres

import (
	"bytes"
	"database/sql/driver"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// untypedMode reports the exec modes in which pgx sends parameters without
// their PostgreSQL types: it encodes each argument by its Go type alone.
func untypedMode(mode pgx.QueryExecMode) bool {
	return mode == pgx.QueryExecModeExec || mode == pgx.QueryExecModeSimpleProtocol
}

// maxStackParams is how many arguments typedArgs resolves without
// allocating.
const maxStackParams = 16

// resolveUntypedParams prepares args for a statement sent without parameter
// types, and reports whether it must be sent with them instead.
//
// Without a parameter type pgx encodes each argument by its Go type alone
// (OID 0, text format). Two kinds of argument cannot be encoded that way:
//
//   - a []byte (directly, as a named []byte type, or as the result of a
//     driver.Valuer such as a custom JSON type returning json.Marshal
//     output). pgx encodes it as bytea, which json and jsonb reject
//     (SQLSTATE 22P02); the right encoding depends on the parameter's type.
//   - a value pgx has no OID-less encode plan for: structs, maps, slices
//     without a pgx array type (named slices, []any, slices of structs),
//     arrays and pointers to them. pgx fails with "unable to encode ...
//     for unknown type (OID 0)". With the parameter's OID its JSON codec
//     marshals them for json/jsonb and its array codecs encode them for
//     arrays, as gorm's prepared mode did in Frame v2. A nil pointer, map
//     or slice is sent as NULL and needs no type.
//
// Such a statement is reported as needing types; the caller then describes
// it (once per connection, cached) and pgx encodes every argument by its
// parameter OID. Statements whose arguments are all encodable stay on the
// untyped path with no extra round trip; primitives are recognised by a type
// switch and other types by a per-connection cache (see paramTypes).
//
// Each driver.Valuer pgx has no native encoding for is replaced by its
// Value result, so Value runs exactly once per argument. That is what pgx
// would encode in either case: untyped, it calls Value and encodes the
// result with OID 0; typed, its Valuer plan encodes the result by OID, and
// its fallback for a string result that fails to encode is never needed
// because pgx sends string arguments in text format, which the server
// parses for any type.
func resolveUntypedParams(pt *paramTypes, args []any) bool {
	needsTypes := false
	for i, arg := range args {
		switch v := arg.(type) {
		case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64:
			continue
		case time.Time:
			args[i] = pt.timeText(v)
			continue
		case []byte:
			needsTypes = true
			continue
		case driver.Valuer:
			value, ok := resolveValuer(pt.m, v)
			if !ok {
				continue
			}
			args[i] = value
			arg = value
		}
		switch v := arg.(type) {
		case time.Time:
			args[i] = pt.timeText(v)
			continue
		case *time.Time:
			if v != nil {
				args[i] = pt.timeText(*v)
				continue
			}
		}
		if !needsTypes && pt.needsType(arg) {
			needsTypes = true
		}
	}
	return needsTypes
}

// timeText encodes t as text with its own wall clock and UTC offset, e.g.
// "2026-11-29 01:30:00.123456+03:00:00".
//
// Untyped, pgx encodes a time.Time as timestamptz text in UTC. The server
// reads that correctly for a timestamptz parameter, but for a timestamp
// or date parameter it keeps the UTC wall clock, whereas pgx's typed
// encoders (cache_statement, and the typed path used for []byte and
// composite arguments; Frame v2 typed every parameter) send t's own wall
// clock. With the offset in the text the server stores the same values
// as the typed modes for every parameter type: timestamptz the instant
// (the offset is applied), timestamp and date the wall clock (Postgres
// ignores an offset for them). Like pgx's own encoding the text is sent as
// an untyped string, so parameter inference and the simple protocol's
// quoting are unchanged. Fractional seconds are truncated to microseconds,
// as pgx truncates them.
func (pt *paramTypes) timeText(t time.Time) string {
	_, offset := t.Zone()
	wall := t.UTC().Add(time.Duration(offset) * time.Second)
	if year := wall.Year(); year >= 1 && year <= maxTextYear {
		var b timeTextBuf
		n := b.wallClock(wall)
		n = b.offset(n, offset)
		return string(b[:n])
	}
	// Years outside 1..9999 (BC, five digits): the wall clock as pgx writes
	// a timestamp, then the offset before any era.
	buf, err := pt.m.Encode(pgtype.TimestampOID, pgtype.TextFormatCode, t, nil)
	if err != nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	era := ""
	if bytes.HasSuffix(buf, []byte(" BC")) {
		buf, era = buf[:len(buf)-len(" BC")], " BC"
	}
	var b timeTextBuf
	n := b.offset(0, offset)
	return string(buf) + string(b[:n]) + era
}

const (
	fieldDigits    = 2
	fractionDigits = 6
	secondsPerMin  = 60
	secondsPerHour = 3600
	decimalBase    = 10
	maxTextYear    = 9999
)

// timeTextBuf holds "YYYY-MM-DD hh:mm:ss.ffffff+hh:mm:ss". It is written
// by index so it stays on the stack.
type timeTextBuf [35]byte

// wallClock writes "YYYY-MM-DD hh:mm:ss[.ffffff]" of a UTC time with a
// four-digit year and returns the length written.
//
//nolint:mnd // byte positions of the fixed layout
func (b *timeTextBuf) wallClock(t time.Time) int {
	year, month, day := t.Date()
	hour, minute, sec := t.Clock()
	b.digits(0, year/(decimalBase*decimalBase), fieldDigits)
	b.digits(2, year%(decimalBase*decimalBase), fieldDigits)
	b[4] = '-'
	b.digits(5, int(month), fieldDigits)
	b[7] = '-'
	b.digits(8, day, fieldDigits)
	b[10] = ' '
	b.digits(11, hour, fieldDigits)
	b[13] = ':'
	b.digits(14, minute, fieldDigits)
	b[16] = ':'
	b.digits(17, sec, fieldDigits)
	n := 19
	if usec := t.Nanosecond() / int(time.Microsecond); usec != 0 {
		b[n] = '.'
		b.digits(n+1, usec, fractionDigits)
		n += 1 + fractionDigits
		for b[n-1] == '0' {
			n--
		}
	}
	return n
}

// offset writes a UTC offset in seconds as "+hh:mm:ss" at n and returns
// the new length.
//
//nolint:mnd // byte positions of the fixed layout
func (b *timeTextBuf) offset(n, offset int) int {
	b[n] = '+'
	if offset < 0 {
		b[n], offset = '-', -offset
	}
	b.digits(n+1, offset/secondsPerHour, fieldDigits)
	b[n+3] = ':'
	b.digits(n+4, offset/secondsPerMin%secondsPerMin, fieldDigits)
	b[n+6] = ':'
	b.digits(n+7, offset%secondsPerMin, fieldDigits)
	return n + 9 // len("+hh:mm:ss")
}

// digits writes v zero-padded to width digits at i.
func (b *timeTextBuf) digits(i, v, width int) {
	for j := i + width - 1; j >= i; j-- {
		b[j] = byte('0' + v%decimalBase)
		v /= decimalBase
	}
}

// maxParamTypes bounds the per-connection cache of argument types. Go
// programs bind a fixed set of types; past the bound types are classified
// on every use instead of being cached.
const maxParamTypes = 1024

// paramTypes classifies argument types for one connection's type map.
// A connection is used by one goroutine at a time, so it needs no lock.
type paramTypes struct {
	m *pgtype.Map
	// needs caches, per Go type outside the primitive fast path, whether
	// an argument of that type must be encoded by its parameter OID. It is
	// filled as types are first bound; types registered on the map after
	// that are not reconsidered.
	needs map[reflect.Type]bool
}

func newParamTypes(m *pgtype.Map) *paramTypes {
	return &paramTypes{m: m, needs: make(map[reflect.Type]bool)}
}

// needsType reports whether arg cannot be encoded without its parameter's
// type (see resolveUntypedParams).
func (pt *paramTypes) needsType(arg any) bool {
	switch arg.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
		float32, float64, time.Time:
		return false
	case []byte:
		return true
	}
	t := reflect.TypeOf(arg)
	needs, ok := pt.needs[t]
	if !ok {
		// A named []byte has an OID-less plan (bytea) but has the same json
		// problem as []byte.
		needs = isByteSlice(t) || pt.m.PlanEncode(0, pgtype.TextFormatCode, arg) == nil
		if len(pt.needs) < maxParamTypes {
			pt.needs[t] = needs
		}
	}
	// pgx encodes a nil pointer, map or slice as NULL before it looks for a
	// plan, so it needs no type.
	return needs && !isNilValue(arg)
}

// isNilValue reports a nil pointer, map or slice.
func isNilValue(arg any) bool {
	v := reflect.ValueOf(arg)
	k := v.Kind()
	return (k == reflect.Pointer || k == reflect.Map || k == reflect.Slice) && v.IsNil()
}

// resolveValuer returns v.Value() when pgx would call it for an untyped
// parameter. It reports false for values pgx encodes natively (its own
// types), nil pointers (pgx decides whether they are NULL) and Value errors
// (pgx reports them when it encodes the original argument).
func resolveValuer(m *pgtype.Map, v driver.Valuer) (driver.Value, bool) {
	if _, native := v.(pgtype.TextValuer); native {
		return nil, false
	}
	if _, native := m.TypeForValue(v); native {
		return nil, false
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return nil, false
	}
	value, err := v.Value()
	if err != nil {
		return nil, false
	}
	return value, true
}

// isByteSlice reports a []byte kind (json.RawMessage, type Raw []byte),
// which pgx encodes through its underlying []byte.
func isByteSlice(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
}

// isPgxOption reports a leading pgx option argument (see parseOptions).
func isPgxOption(arg any) bool {
	switch arg.(type) {
	case pgx.QueryExecMode, pgx.QueryRewriter, pgx.QueryResultFormats, pgx.QueryResultFormatsByOID:
		return true
	}
	return false
}
