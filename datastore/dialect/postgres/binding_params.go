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

// maxStackParams is how many original driver.Valuer arguments
// resolveUntypedParams keeps without allocating.
const maxStackParams = 16

// resolveUntypedParams prepares args for a statement sent without parameter
// types, and reports whether it must be sent with them instead.
//
// Without a parameter type pgx encodes a []byte as bytea (text \x... or a
// '\x...' literal). That is right for a bytea parameter but is rejected by
// json and jsonb (SQLSTATE 22P02), and the encoding cannot be chosen
// without knowing the parameter's type. So a statement carrying a []byte
// (directly, as a named []byte type, or as the result of a driver.Valuer
// such as a custom JSON type returning json.Marshal output) is reported as
// needing types; the caller then describes it (once per connection, cached)
// and pgx encodes every argument by its parameter OID, as it did when gorm
// prepared every statement.
//
// Each driver.Valuer pgx has no native encoding for is resolved here, so the
// common case costs no extra Value call: untyped, pgx would encode exactly
// the Value result (it calls Value and encodes the result with OID 0).
// []byte results are kept even for a typed statement, where pgx's Valuer
// plan would encode the same []byte by OID. Other results are put back when
// the statement turns out to need types, so pgx's Valuer plan (with its
// text fallback for string results) still runs on them.
func resolveUntypedParams(m *pgtype.Map, args []any) bool {
	needsTypes := false
	var stack [maxStackParams]struct {
		i int
		v any
	}
	resolved := stack[:0]
	for i, arg := range args {
		switch v := arg.(type) {
		case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, time.Time:
		case []byte:
			needsTypes = true
		case driver.Valuer:
			value, ok := resolveValuer(m, v)
			if !ok {
				continue
			}
			if _, isBytes := value.([]byte); isBytes {
				needsTypes = true
			} else {
				resolved = append(resolved, struct {
					i int
					v any
				}{i, arg})
			}
			args[i] = value
		default:
			if isByteSlice(v) {
				needsTypes = true
			}
		}
	}
	if needsTypes {
		for _, r := range resolved {
			args[r.i] = r.v
		}
	}
	return needsTypes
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

// isByteSlice reports a named []byte type (json.RawMessage, type Raw []byte)
// without a driver.Valuer, which pgx encodes through its underlying []byte.
func isByteSlice(v any) bool {
	t := reflect.TypeOf(v)
	return t != nil && t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
}

// isPgxOption reports a leading pgx option argument (see parseOptions).
func isPgxOption(arg any) bool {
	switch arg.(type) {
	case pgx.QueryExecMode, pgx.QueryRewriter, pgx.QueryResultFormats, pgx.QueryResultFormatsByOID:
		return true
	}
	return false
}

// typedNamedArgs is resolveUntypedParams for an untyped statement passed
// straight to pgx stdlib (no binding). When the statement needs parameter
// types it returns argsV led by typedMode (cache_describe, or describe_exec
// on connections without a description cache), which makes pgx describe it
// and encode the arguments by OID. Neither prepares a named statement, so
// both stay correct behind transaction-mode poolers. Statements with
// explicit pgx options are returned unchanged.
func typedNamedArgs(m *pgtype.Map, typedMode pgx.QueryExecMode, argsV []driver.NamedValue) []driver.NamedValue {
	if len(argsV) == 0 || isPgxOption(argsV[0].Value) {
		return argsV
	}
	var stack [maxStackParams]any
	var args []any
	if len(argsV) <= maxStackParams {
		args = stack[:len(argsV)]
	} else {
		args = make([]any, len(argsV))
	}
	for i := range argsV {
		args[i] = argsV[i].Value
	}
	needsTypes := resolveUntypedParams(m, args)
	if !needsTypes {
		for i := range argsV {
			argsV[i].Value = args[i]
		}
		return argsV
	}
	out := make([]driver.NamedValue, 0, len(argsV)+1)
	out = append(out, driver.NamedValue{Value: typedMode})
	for i := range argsV {
		nv := argsV[i]
		nv.Value = args[i]
		out = append(out, nv)
	}
	return out
}
