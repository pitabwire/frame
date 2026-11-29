package postgres

import (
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
			float32, float64, time.Time:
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
		if !needsTypes && pt.needsType(arg) {
			needsTypes = true
		}
	}
	return needsTypes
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
