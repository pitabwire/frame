package postgres_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
)

type migrateProbe struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
	Note string
}

func (migrateProbe) TableName() string { return "migrate_probe" }

func (s *PoolerSuite) adminDSNFor(dsn string) string {
	return strings.Replace(dsn, poolerAppUser+":"+poolerAppPass, poolerAdminUser+":"+poolerAdminPass, 1)
}

// gorm's postgres migrator prepends pgx.QueryExecModeSimpleProtocol to
// its introspection queries on an existing table. Option arguments must be
// consumed as pgx does, so a second AutoMigrate works under a binding.
func (s *PoolerSuite) TestAutoMigrateTwiceUnderBinding() {
	ctxs := map[string]func() (tenancy.SecurityMode, context.Context){
		"fail-closed claims": func() (tenancy.SecurityMode, context.Context) {
			return tenancy.ModeFailClosed, claimsFor(tenantName(1))
		},
		"fail-open no claims": func() (tenancy.SecurityMode, context.Context) {
			return tenancy.ModeFailOpen, context.Background()
		},
		"fail-open skip": func() (tenancy.SecurityMode, context.Context) {
			return tenancy.ModeFailOpen, tenancy.WithClaims(context.Background(), &tenancy.Claims{Skip: true})
		},
		"migration": func() (tenancy.SecurityMode, context.Context) {
			return tenancy.ModeFailClosed, tenancy.WithFrameworkMigration(context.Background())
		},
	}
	// Only direct: PgBouncer authenticates the unprivileged app role, which
	// cannot create tables.
	for _, mode := range execModes {
		for _, prepared := range []bool{false, true} {
			for name, mk := range ctxs {
				s.Run(fmt.Sprintf("%s/prepared=%v/%s", mode, prepared, name), func() {
					secMode, ctx := mk()
					db := s.open(
						withExecMode(s.adminDSNFor(s.direct), mode),
						tenpg.New(tenpg.WithSecurityMode(secMode)),
						dialect.ConnectionOptions{MaxOpen: 2, PreparedStatements: prepared},
						prepared,
					)
					s.Require().NoError(db.WithContext(ctx).Migrator().DropTable(&migrateProbe{}))
					s.Require().NoError(db.WithContext(ctx).AutoMigrate(&migrateProbe{}), "first AutoMigrate")
					s.Require().
						NoError(db.WithContext(ctx).AutoMigrate(&migrateProbe{}), "second AutoMigrate (existing table)")
				})
			}
		}
	}
}

// Leading pgx option arguments and query rewriters behave as in pgx.
func (s *PoolerSuite) TestPgxOptionArguments() {
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				ctx := claimsFor(tenantName(2))

				var n int64
				s.Require().NoError(db.WithContext(ctx).
					Raw("SELECT count(*) FROM pooler_rows WHERE name LIKE $1", pgx.QueryExecModeSimpleProtocol, "row-%").
					Scan(&n).Error)
				s.Equal(int64(poolerRowsPerTenant), n, "QueryExecMode option")

				// database/sql directly: gorm would interpret a map argument itself.
				sqlDB, err := db.DB()
				s.Require().NoError(err)
				s.Require().NoError(sqlDB.QueryRowContext(ctx,
					"SELECT count(*) FROM pooler_rows WHERE name = @name OR name = @other",
					pgx.NamedArgs{"name": "row-0", "other": "row-1"}).Scan(&n))
				s.Equal(int64(2), n, "NamedArgs rewriter")

				s.Require().NoError(db.WithContext(ctx).
					Raw("SELECT count(*) FROM pooler_rows WHERE name = $1",
						pgx.QueryResultFormats{pgx.TextFormatCode}, "row-0").Scan(&n).Error)
				s.Equal(int64(1), n, "QueryResultFormats option")

				res, err := sqlDB.ExecContext(ctx, "UPDATE pooler_rows SET name = name WHERE name = @name",
					pgx.QueryExecModeExec, pgx.NamedArgs{"name": "row-2"})
				s.Require().NoError(err)
				affected, _ := res.RowsAffected()
				s.Equal(int64(1), affected, "Exec options")
			})
		}
	}
}
