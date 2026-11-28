package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

//nolint:gochecknoglobals // shared table of pgx exec modes
var execModes = []string{"cache_statement", "exec", "describe_exec", "cache_describe", "simple_protocol"}

func withExecMode(dsn, mode string) string {
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("default_query_exec_mode", mode)
	u.RawQuery = q.Encode()
	return u.String()
}

// typeProbeQuery returns one row covering types whose database/sql
// representation depends on the result format pgx requests.
const typeProbeQuery = `SELECT
	ARRAY[1,2,NULL]::int4[] AS int_arr,
	ARRAY['a','b c']::text[] AS text_arr,
	ARRAY[1.50, 2]::numeric[] AS num_arr,
	12345.6789::numeric AS num,
	'1 day 02:03:04.5'::interval AS ival,
	'10.1.2.3/24'::inet AS inet,
	'(1.5,2)'::point AS pt,
	'a fat cat'::tsvector AS tsv,
	'[1,10)'::int4range AS rng,
	B'1011'::bit(4) AS bits,
	'13:14:15.123456'::time AS t,
	'2026-11-29 10:11:12.123456+03'::timestamptz AS tstz,
	'2026-11-29 10:11:12'::timestamp AS ts,
	'2026-11-29'::date AS d,
	'b5b8d1e6-2c3a-4f7e-9a4c-0d1e2f3a4b5c'::uuid AS id,
	'{"a":1,"b":[1,2]}'::json AS js,
	'{"a":1,"b":[1,2]}'::jsonb AS jsb,
	'\xdeadbeef'::bytea AS bin,
	true AS flag,
	1.25::float8 AS f8,
	NULL::int4 AS null_int,
	NULL::text AS null_text,
	NULL::int4[] AS null_arr,
	$1::int8 AS arg_int,
	$2::text AS arg_text,
	$3::timestamptz AS arg_ts`

func scanAll(rows *sql.Rows) ([][]any, []string, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	types, _ := rows.ColumnTypes()
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.DatabaseTypeName()
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err = rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b) // compare bytes by value
			}
		}
		out = append(out, vals)
	}
	return out, names, rows.Err()
}

// Bound statements must return exactly what plain pgx stdlib returns, for
// every exec mode, outside and inside transactions, direct and behind
// PgBouncer transaction mode.
func (s *PoolerSuite) TestBoundResultsMatchStdlib() {
	args := []any{int64(42), "héllo", "2026-01-02T03:04:05Z"}
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				dsn := withExecMode(target.dsn, mode)
				cfg, err := pgx.ParseConfig(dsn)
				s.Require().NoError(err)
				plain := stdlib.OpenDB(*cfg)
				defer plain.Close()

				want, wantTypes, err := scanAll(must(plain.QueryContext(context.Background(), typeProbeQuery, args...)))
				s.Require().NoError(err)

				bound := s.open(dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				sqlDB, err := bound.DB()
				s.Require().NoError(err)
				ctx := claimsFor(tenantName(1))

				got, gotTypes, err := scanAll(must(sqlDB.QueryContext(ctx, typeProbeQuery, args...)))
				s.Require().NoError(err, "outside a transaction")
				s.Equal(want, got, "outside a transaction")
				s.Equal(wantTypes, gotTypes)

				tx, err := sqlDB.BeginTx(ctx, nil)
				s.Require().NoError(err)
				got, _, err = scanAll(must(tx.QueryContext(ctx, typeProbeQuery, args...)))
				s.Require().NoError(err, "inside a transaction")
				s.Equal(want, got, "inside a transaction")
				s.Require().NoError(tx.Commit())

				stmt, err := sqlDB.PrepareContext(ctx, typeProbeQuery)
				s.Require().NoError(err)
				defer stmt.Close()
				got, _, err = scanAll(must(stmt.QueryContext(ctx, args...)))
				s.Require().NoError(err, "prepared statement")
				s.Equal(want, got, "prepared statement")
			})
		}
	}
}

func must(rows *sql.Rows, err error) *sql.Rows {
	if err != nil {
		panic(err)
	}
	return rows
}

// set_config(..., true) made inside a savepoint is discarded by ROLLBACK TO
// SAVEPOINT. The binding is re-sent with every statement, so no statement
// after a rollback-to-savepoint runs unbound.
func (s *PoolerSuite) TestSavepointRollbackKeepsBinding() {
	for _, mode := range []tenancy.SecurityMode{tenancy.ModeFailOpen, tenancy.ModeFailClosed} {
		s.Run(fmt.Sprintf("raw/%v", mode), func() {
			db := s.open(
				s.direct,
				tenpg.New(tenpg.WithSecurityMode(mode)),
				dialect.ConnectionOptions{MaxOpen: 2},
				false,
			)
			sqlDB, err := db.DB()
			s.Require().NoError(err)
			ctx := claimsFor(tenantName(2))
			conn, err := sqlDB.Conn(ctx)
			s.Require().NoError(err)
			defer conn.Close()

			count := func() int64 {
				var n int64
				s.Require().NoError(conn.QueryRowContext(ctx, "SELECT count(*) FROM pooler_rows").Scan(&n))
				return n
			}
			for _, stmt := range []string{"BEGIN", "SAVEPOINT sp"} {
				_, err = conn.ExecContext(ctx, stmt)
				s.Require().NoError(err)
			}
			s.Equal(int64(poolerRowsPerTenant), count())
			_, err = conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sp")
			s.Require().NoError(err)
			s.Equal(int64(poolerRowsPerTenant), count(), "statement after ROLLBACK TO SAVEPOINT must stay bound")
			_, err = conn.ExecContext(ctx, "COMMIT")
			s.Require().NoError(err)
		})
	}

	s.Run("reviewer sequence: unbound BEGIN then claims", func() {
		db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailOpen)),
			dialect.ConnectionOptions{MaxOpen: 2}, false)
		sqlDB, err := db.DB()
		s.Require().NoError(err)
		bg := context.Background()
		conn, err := sqlDB.Conn(bg)
		s.Require().NoError(err)
		defer conn.Close()
		_, err = conn.ExecContext(bg, "BEGIN")
		s.Require().NoError(err)
		_, err = conn.ExecContext(bg, "SAVEPOINT sp")
		s.Require().NoError(err)
		var n int64
		err = conn.QueryRowContext(claimsFor(tenantName(2)), "SELECT count(*) FROM pooler_rows").Scan(&n)
		s.Require().ErrorIs(err, dialectpg.ErrBindingChangedInTransaction,
			"claims cannot be attached to a transaction already running unbound")
		_, _ = conn.ExecContext(bg, "ROLLBACK")
	})

	s.Run("BeginTx with gorm nested rollback", func() {
		db := s.open(s.txnPooler, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
			dialect.ConnectionOptions{MaxOpen: 2, PreparedStatements: true}, false)
		var after int64
		s.Require().NoError(db.WithContext(claimsFor(tenantName(3))).Transaction(func(tx *gorm.DB) error {
			_ = tx.Transaction(func(nested *gorm.DB) error {
				var n int64
				if err := nested.Model(&poolerRow{}).Count(&n).Error; err != nil {
					return err
				}
				return errors.New("roll back the savepoint")
			})
			return tx.Model(&poolerRow{}).Count(&after).Error
		}))
		s.Equal(int64(poolerRowsPerTenant), after)
	})
}

// Argument-less multi-statement Exec works under a binding in every exec
// mode (pgx runs it as one simple query), and reports the last statement.
func (s *PoolerSuite) TestMultiStatementExec() {
	for _, mode := range execModes {
		s.Run(mode, func() {
			db := s.open(withExecMode(s.txnPooler, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 2}, false)
			res := db.WithContext(claimsFor(tenantName(4))).
				Exec("UPDATE pooler_rows SET name = name; UPDATE pooler_rows SET name = name WHERE true")
			s.Require().NoError(res.Error)
			s.Equal(int64(poolerRowsPerTenant), res.RowsAffected)
		})
	}
}

// A failing caller statement is reported as itself, not as a binding error.
func (s *PoolerSuite) TestStatementErrorsAreNotBindingErrors() {
	for _, mode := range execModes {
		s.Run(mode, func() {
			db := s.open(withExecMode(s.direct, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 2}, false)
			ctx := claimsFor(tenantName(1))
			for _, q := range []string{"SELECT * FROM no_such_table WHERE id = ?", "SELEC broken"} {
				var n int64
				err := db.WithContext(ctx).Raw(q, 1).Scan(&n).Error
				s.Require().Error(err)
				s.NotContains(err.Error(), "apply transaction binding", q)
			}
		})
	}
}

// sql.Conn.Raw exposes the native connection for COPY / LISTEN; it is
// documented as unbound.
func (s *PoolerSuite) TestUnboundConnEscapeHatch() {
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 2}, false)
	sqlDB, err := db.DB()
	s.Require().NoError(err)
	ctx := claimsFor(tenantName(1))
	conn, err := sqlDB.Conn(ctx)
	s.Require().NoError(err)
	defer conn.Close()

	s.Require().NoError(conn.Raw(func(dc any) error {
		u, ok := dc.(dialectpg.UnboundConn)
		s.Require().True(ok)
		s.NotNil(u.UnboundStdlibConn())
		var bound *string
		if qErr := u.UnboundPgxConn().QueryRow(ctx,
			"SELECT nullif(current_setting('app.tenant_id', true), '')").Scan(&bound); qErr != nil {
			return qErr
		}
		s.Nil(bound, "statements on the unbound conn carry no binding")
		return u.UnboundPgxConn().Ping(ctx)
	}))
}

// Claim values are bind parameters, never SQL text: hostile values cannot
// change statement structure in any exec mode, inside or outside a
// transaction, on the multi-statement path, or behind PgBouncer.
func (s *PoolerSuite) TestHostileClaimValuesNeverAlterSQL() {
	hostile := []string{
		`t'; DROP TABLE pooler_rows; --`,
		`t\'; SELECT 1; --`,
		`$1`, `$2 $1`, `E'\x41'`, `t"; --`, `a;b`, `\\`, `'`, `''`, `x' OR '1'='1`,
	}
	targets := []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}}
	for _, target := range targets {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				for _, tenant := range hostile {
					ctx := tenancy.WithClaims(context.Background(), &tenancy.Claims{TenantID: tenant})
					var bound string
					s.Require().NoError(db.WithContext(ctx).
						Raw("SELECT current_setting('app.tenant_id', true)").Scan(&bound).Error, tenant)
					s.Equal(tenant, bound, "claim value reaches Postgres verbatim")

					var n int64
					s.Require().NoError(db.WithContext(ctx).Model(&poolerRow{}).Count(&n).Error)
					s.Zero(n, "a hostile tenant id matches no rows")

					res := db.WithContext(ctx).Exec("UPDATE pooler_rows SET name = name; SELECT 1")
					s.Require().NoError(res.Error, "multi-statement path")

					s.Require().NoError(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						return tx.Raw("SELECT current_setting('app.tenant_id', true)").Scan(&bound).Error
					}))
					s.Equal(tenant, bound)
				}
				var total int64
				s.Require().NoError(db.WithContext(tenancy.WithFrameworkMigration(context.Background())).
					Model(&poolerRow{}).Count(&total).Error)
				s.Equal(int64(poolerTenants*poolerRowsPerTenant), total, "table intact")
			})
		}
	}

	s.Run("NUL is rejected, not injected", func() {
		db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
			dialect.ConnectionOptions{MaxOpen: 2}, false)
		ctx := tenancy.WithClaims(context.Background(), &tenancy.Claims{TenantID: "t\x00x"})
		var n int64
		s.Require().Error(db.WithContext(ctx).Model(&poolerRow{}).Count(&n).Error)
	})
}
