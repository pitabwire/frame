package pool_test

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/stretchr/testify/require"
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
