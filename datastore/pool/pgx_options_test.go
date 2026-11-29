package pool_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/stretchr/testify/require"
)

type pgxOptionsRow struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
}

// TestPgxQueryOptionsUnderTenancyBinding runs frame's pool (gorm PrepareStmt
// always off) under the default tenancy provider and passes pgx query
// options as leading arguments, as gorm's postgres migrator does: ColumnTypes
// prepends pgx.QueryExecModeSimpleProtocol whenever gorm PrepareStmt is off,
// so a second AutoMigrate of an existing table exercises it.
func (s *SaturationTestSuite) TestPgxQueryOptionsUnderTenancyBinding() {
	contexts := map[string]func(context.Context) context.Context{
		"claims": func(ctx context.Context) context.Context {
			return tenancy.WithClaims(
				ctx,
				&tenancy.Claims{TenantID: boundTenant, PartitionIDs: []string{"partition-a"}},
			)
		},
		"skip": func(ctx context.Context) context.Context {
			return tenancy.WithClaims(ctx, &tenancy.Claims{Skip: true})
		},
	}

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, prepared := range []bool{false, true} {
			for name, withCtx := range contexts {
				t.Run(name, func(t *testing.T) {
					ctx := t.Context()
					dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()
					p := pool.NewPool(ctx)
					require.NoError(t, p.AddConnection(ctx,
						pool.WithConnection(dsn, false),
						pool.WithPreferSimpleProtocol(!prepared),
						pool.WithPreparedStatements(prepared),
					))
					defer p.Close(context.Background())

					db := p.DB(ctx, false).WithContext(withCtx(ctx))

					// The second run inspects the existing table's columns.
					require.NoError(t, db.AutoMigrate(&pgxOptionsRow{}))
					require.NoError(t, db.AutoMigrate(&pgxOptionsRow{}))

					var got int
					require.NoError(t, db.Raw("SELECT $1::int", pgx.QueryExecModeSimpleProtocol, 7).Scan(&got).Error)
					require.Equal(t, 7, got)
					require.NoError(t, db.Exec("SELECT $1::int", pgx.QueryExecModeExec, 7).Error)
				})
			}
		}
	})
}
