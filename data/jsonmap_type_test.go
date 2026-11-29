package data_test

import (
	"database/sql/driver"
	"testing"

	"github.com/pitabwire/frame/v3/data"
	"github.com/stretchr/testify/require"
)

func TestJSONMapValuerReachableFromValueAndPointer(t *testing.T) {
	m := data.JSONMap{"a": "b"}
	cases := []struct {
		name string
		arg  any
		want driver.Value
	}{
		{"value", m, `{"a":"b"}`},
		{"pointer", &m, `{"a":"b"}`},
		{"nil map", data.JSONMap(nil), nil},
		{"nil pointer", (*data.JSONMap)(nil), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// DefaultParameterConverter is what database/sql applies to
			// arguments; it must find the Valuer on both forms.
			got, err := driver.DefaultParameterConverter.ConvertValue(tc.arg)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
