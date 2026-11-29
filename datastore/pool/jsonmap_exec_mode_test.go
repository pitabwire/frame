package pool_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/url"
	"testing"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type jsonMapRow struct {
	ID       int64 `gorm:"primaryKey"`
	Props    data.JSONMap
	OptProps *data.JSONMap
}

// TestJSONMapRoundTripsInEveryExecMode writes and reads data.JSONMap
// columns through every pgx exec mode the pool can select. pgx only
// encodes an unknown-OID parameter through driver.Valuer, so this fails
// with "unable to encode ... for unknown type (OID 0)" whenever the
// Valuer is not reachable from the value gorm binds.
func (s *SaturationTestSuite) TestJSONMapRoundTripsInEveryExecMode() {
	cases := []struct {
		name string
		opts []pool.Option
	}{
		{"pool defaults", nil},
		{"simple protocol with prepared statements", []pool.Option{
			pool.WithPreferSimpleProtocol(true), pool.WithPreparedStatements(true)}},
		{"simple protocol", []pool.Option{
			pool.WithPreferSimpleProtocol(true), pool.WithPreparedStatements(false)}},
		{"extended protocol exec", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(false)}},
		{"extended protocol statement cache", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(true)}},
	}

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()

				p := pool.NewPool(ctx, pool.WithTenancyProvider(nil))
				require.NoError(
					t,
					p.AddConnection(ctx, append([]pool.Option{pool.WithConnection(dsn, false)}, tc.opts...)...),
				)
				defer p.Close(context.Background())

				db := p.DB(ctx, false)
				require.NoError(t, db.Migrator().DropTable(&jsonMapRow{}))
				require.NoError(t, db.AutoMigrate(&jsonMapRow{}))

				opt := data.JSONMap{"nested": map[string]any{"k": "v"}}
				row := &jsonMapRow{Props: data.JSONMap{"a": "b", "n": 1}, OptProps: &opt}
				require.NoError(t, db.Create(row).Error)

				require.NoError(t, db.Model(row).Update("props", data.JSONMap{"a": "c"}).Error)
				require.NoError(t, db.Model(row).Updates(map[string]any{"opt_props": data.JSONMap{"x": true}}).Error)
				require.NoError(t, db.Create(&jsonMapRow{}).Error, "nil JSONMap must store NULL")

				var got jsonMapRow
				require.NoError(t, db.First(&got, row.ID).Error)
				require.Equal(t, "c", got.Props.GetString("a"))
				require.NotNil(t, got.OptProps)
				require.Equal(t, true, (*got.OptProps)["x"])

				var nilCount int64
				require.NoError(t, db.Model(&jsonMapRow{}).Where("props IS NULL").Count(&nilCount).Error)
				require.Equal(t, int64(1), nilCount)
			})
		}
	})
}

// bytesJSONValue is a custom JSON type whose Value returns json.Marshal
// output ([]byte), as many applications define.
//
//nolint:recvcheck // Value needs a value receiver to be reachable from bound values; Scan must mutate.
type bytesJSONValue map[string]any

func (j bytesJSONValue) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil //nolint:nilnil // a nil map is SQL NULL
	}
	return json.Marshal(map[string]any(j))
}

func (j *bytesJSONValue) Scan(src any) error {
	b, ok := src.([]byte)
	if !ok {
		s, isString := src.(string)
		if !isString {
			return fmt.Errorf("bytesJSONValue: cannot scan %T", src)
		}
		b = []byte(s)
	}
	return json.Unmarshal(b, (*map[string]any)(j))
}

type bytesJSONRow struct {
	ID     int64          `gorm:"primaryKey"`
	Doc    bytesJSONValue `gorm:"type:jsonb"`
	DocTxt bytesJSONValue `gorm:"type:json"`
	Raw    []byte         `gorm:"type:jsonb"`
	Blob   []byte         `gorm:"type:bytea"`
}

// TestBytesJSONRoundTripsInEveryExecMode binds []byte-valued JSON (a
// driver.Valuer returning json.Marshal output, and plain []byte) to json and
// jsonb columns, and []byte to bytea, through every exec mode the pool can
// select, without a tenancy provider. Encoding []byte as bytea for an
// untyped parameter is rejected by the server as json (SQLSTATE 22P02).
func (s *SaturationTestSuite) TestBytesJSONRoundTripsInEveryExecMode() {
	cases := []struct {
		name  string
		opts  []pool.Option
		query string // extra DSN parameters
	}{
		{"pool defaults", nil, ""},
		{"simple protocol", []pool.Option{
			pool.WithPreferSimpleProtocol(true), pool.WithPreparedStatements(false)}, ""},
		{"extended protocol exec", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(false)}, ""},
		{"extended protocol statement cache", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(true)}, ""},
		{"simple protocol without a description cache", nil, "description_cache_capacity=0"},
	}
	blob := []byte{0x00, '\\', 'x', '\'', 0xff}

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()
				if tc.query != "" {
					u, err := url.Parse(dsn)
					require.NoError(t, err)
					u.RawQuery += "&" + tc.query
					dsn = u.String()
				}

				p := pool.NewPool(ctx, pool.WithTenancyProvider(nil))
				require.NoError(
					t,
					p.AddConnection(ctx, append([]pool.Option{pool.WithConnection(dsn, false)}, tc.opts...)...),
				)
				defer p.Close(context.Background())

				db := p.DB(ctx, false)
				require.NoError(t, db.Migrator().DropTable(&bytesJSONRow{}))
				require.NoError(t, db.AutoMigrate(&bytesJSONRow{}))

				row := &bytesJSONRow{
					Doc: bytesJSONValue{"a": "b"}, DocTxt: bytesJSONValue{"t": true},
					Raw: []byte(`{"r":1}`), Blob: blob,
				}
				require.NoError(t, db.Create(row).Error)
				require.NoError(t, db.Model(row).Update("doc", bytesJSONValue{"a": "c"}).Error)

				var n int64
				require.NoError(t, db.Model(&bytesJSONRow{}).Where("doc @> ?", []byte(`{"a":"c"}`)).Count(&n).Error)
				require.Equal(t, int64(1), n)

				var got bytesJSONRow
				require.NoError(t, db.First(&got, row.ID).Error)
				require.Equal(t, "c", got.Doc["a"])
				require.Equal(t, true, got.DocTxt["t"])
				require.JSONEq(t, `{"r":1}`, string(got.Raw))
				require.Equal(t, blob, got.Blob)
			})
		}
	})
}

type compositeAddr struct {
	Street string `json:"street"`
	Zip    int    `json:"zip"`
}

type compositeProfile struct {
	Name  string          `json:"name"`
	Addr  compositeAddr   `json:"addr"`
	Ptr   *compositeAddr  `json:"ptr"`
	Items []compositeAddr `json:"items"`
	Meta  map[string]any  `json:"meta"`
}

type compositeTags []string

type compositeRow struct {
	ID   int64  `gorm:"primaryKey"`
	Doc  []byte `gorm:"type:jsonb"`
	Tags []byte `gorm:"type:text[]"`
	Blob []byte `gorm:"type:bytea"`
	Note string
}

// TestCompositeValuesRoundTripInEveryExecMode binds structs, maps, slices
// and pointers to them through every exec mode the pool can select, with and
// without the default tenancy provider. pgx has no OID-less encoding for
// them; they bind by the described parameter type.
func (s *SaturationTestSuite) TestCompositeValuesRoundTripInEveryExecMode() {
	modes := []struct {
		name string
		opts []pool.Option
	}{
		{"pool defaults", nil},
		{"simple protocol", []pool.Option{
			pool.WithPreferSimpleProtocol(true), pool.WithPreparedStatements(false)}},
		{"extended protocol exec", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(false)}},
		{"extended protocol statement cache", []pool.Option{
			pool.WithPreferSimpleProtocol(false), pool.WithPreparedStatements(true)}},
	}
	profile := compositeProfile{
		Name: "p", Addr: compositeAddr{Street: "main", Zip: 1}, Ptr: &compositeAddr{Street: "ptr"},
		Items: []compositeAddr{{Street: "i"}}, Meta: map[string]any{"deep": map[string]any{"z": true}},
	}
	const profileJSON = `{"name":"p","addr":{"street":"main","zip":1},"ptr":{"street":"ptr","zip":0},
		"items":[{"street":"i","zip":0}],"meta":{"deep":{"z":true}}}`

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, provider := range []string{"no provider", "default provider"} {
			for _, tc := range modes {
				t.Run(provider+"/"+tc.name, func(t *testing.T) {
					ctx := t.Context()
					dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()
					var p pool.Pool
					if provider == "no provider" {
						p = pool.NewPool(ctx, pool.WithTenancyProvider(nil))
					} else {
						p = pool.NewPool(ctx)
						ctx = tenancy.WithClaims(ctx, &tenancy.Claims{Skip: true})
					}
					require.NoError(t, p.AddConnection(ctx,
						append([]pool.Option{pool.WithConnection(dsn, false)}, tc.opts...)...))
					defer p.Close(context.Background())

					db := p.DB(ctx, false)
					require.NoError(t, db.Migrator().DropTable(&compositeRow{}))
					require.NoError(t, db.AutoMigrate(&compositeRow{}))

					row := &compositeRow{Note: "n"}
					require.NoError(t, db.Create(row).Error)
					require.NoError(t, db.Model(row).Updates(map[string]any{"doc": profile, "note": "u"}).Error)
					requireText(t, db, row.ID, "doc", func(got string) { require.JSONEq(t, profileJSON, got) })

					require.NoError(t, db.Model(row).Update("doc", &map[string]compositeAddr{"k": {Zip: 2}}).Error)
					requireText(t, db, row.ID, "doc", func(got string) {
						require.JSONEq(t, `{"k":{"street":"","zip":2}}`, got)
					})

					// gorm expands slice arguments itself; bind one through database/sql.
					sqlDB, err := db.DB()
					require.NoError(t, err)
					_, err = sqlDB.ExecContext(ctx, "UPDATE composite_rows SET tags = $1, blob = $2 WHERE id = $3",
						compositeTags{"a", "b"}, []byte{0, 1}, row.ID)
					require.NoError(t, err)
					requireText(t, db, row.ID, "tags", func(got string) { require.Equal(t, "{a,b}", got) })
					requireText(t, db, row.ID, "blob", func(got string) { require.Equal(t, `\x0001`, got) })

					var n int64
					require.NoError(t, db.Model(&compositeRow{}).
						Where("doc @> ?", map[string]any{"k": map[string]any{"zip": 2}}).Count(&n).Error)
					require.Equal(t, int64(1), n)
				})
			}
		}
	})
}

func requireText(t *testing.T, db *gorm.DB, id int64, column string, check func(string)) {
	t.Helper()
	var got string
	require.NoError(t, db.Raw("SELECT "+column+"::text FROM composite_rows WHERE id = ?", id).Scan(&got).Error)
	check(got)
}
