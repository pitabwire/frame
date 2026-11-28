package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

func (s *PoolerSuite) adminDB() *sql.DB {
	adminDSN := strings.Replace(s.direct, poolerAppUser+":"+poolerAppPass, poolerAdminUser+":"+poolerAdminPass, 1)
	db, err := sql.Open("pgx", adminDSN)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = db.Close() })
	return db
}

func (s *PoolerSuite) countWhere(where string) int64 {
	var n int64
	s.Require().NoError(s.adminDB().QueryRow("SELECT count(*) FROM pooler_rows WHERE " + where).Scan(&n))
	return n
}

// Multi-statement Exec inside a bound transaction works and does not poison
// the transaction, in every exec mode, direct and behind PgBouncer.
func (s *PoolerSuite) TestMultiStatementExecInsideTransaction() {
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				var after int64
				err := db.WithContext(claimsFor(tenantName(4))).Transaction(func(tx *gorm.DB) error {
					res := tx.Exec("UPDATE pooler_rows SET name = name; UPDATE pooler_rows SET name = name WHERE true")
					if res.Error != nil {
						return res.Error
					}
					if res.RowsAffected != poolerRowsPerTenant {
						return fmt.Errorf("rows affected %d", res.RowsAffected)
					}
					return tx.Model(&poolerRow{}).Count(&after).Error
				})
				s.Require().NoError(err)
				s.Equal(int64(poolerRowsPerTenant), after, "the transaction is still usable and bound")
			})
		}
	}
}

// Transaction control inside a multi-statement Exec under claims is
// refused: statements after an embedded COMMIT would otherwise run outside
// the bound transaction.
func (s *PoolerSuite) TestMultiStatementExecRefusesTransactionControl() {
	for _, mode := range []tenancy.SecurityMode{tenancy.ModeFailOpen, tenancy.ModeFailClosed} {
		s.Run(fmt.Sprint(mode), func() {
			db := s.open(
				s.direct,
				tenpg.New(tenpg.WithSecurityMode(mode)),
				dialect.ConnectionOptions{MaxOpen: 2},
				false,
			)
			ctx := claimsFor(tenantName(5))
			for _, q := range []string{
				"SELECT 1; COMMIT; UPDATE pooler_rows SET name = 'escaped'",
				"select 1; commit; update pooler_rows set name = 'escaped'",
				"SELECT 1; END; UPDATE pooler_rows SET name = 'escaped'",
				"SELECT 1; ROLLBACK; UPDATE pooler_rows SET name = 'escaped'",
				"SELECT 1; BEGIN; UPDATE pooler_rows SET name = 'escaped'",
				"SELECT 1; /* c */ COMMIT AND CHAIN; UPDATE pooler_rows SET name = 'escaped'",
			} {
				err := db.WithContext(ctx).Exec(q).Error
				s.Require().ErrorIs(err, dialectpg.ErrTransactionControlInBoundExec, q)
			}
			s.Zero(s.countWhere("name = 'escaped'"))
			// Quoted or dollar-quoted text that merely contains COMMIT is fine.
			s.Require().NoError(db.WithContext(ctx).
				Exec("SELECT 'COMMIT; x'; SELECT $$ROLLBACK;$$; UPDATE pooler_rows SET name = name").Error)
		})
	}
}

// FailClosed is closed at the database too: a statement that escapes the
// binder (e.g. on the unbound connection) sees no tenant rows.
func (s *PoolerSuite) TestUnboundStatementsSeeNothingWhenClosed() {
	db := s.open(
		s.direct,
		tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 2},
		false,
	)
	sqlDB, err := db.DB()
	s.Require().NoError(err)
	conn, err := sqlDB.Conn(context.Background())
	s.Require().NoError(err)
	defer conn.Close()
	var n int64
	s.Require().NoError(conn.Raw(func(dc any) error {
		return dc.(dialectpg.UnboundConn).UnboundPgxConn().
			QueryRow(context.Background(), "SELECT count(*) FROM pooler_rows").Scan(&n)
	}))
	s.Zero(n, "unbound statements must not be match-all")

	// Global contexts still see everything, through the explicit marker.
	s.Require().NoError(db.WithContext(tenancy.WithFrameworkMigration(context.Background())).
		Model(&poolerRow{}).Count(&n).Error)
	s.Equal(int64(poolerTenants*poolerRowsPerTenant), n)
}

// Statements that cannot run in a transaction block work from global
// (match-all) contexts and are rejected under claims.
func (s *PoolerSuite) TestNonTransactionalStatements() {
	for _, mode := range []string{"exec", "cache_statement", "simple_protocol"} {
		s.Run(mode, func() {
			db := s.open(withExecMode(s.direct, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailOpen)),
				dialect.ConnectionOptions{MaxOpen: 2}, false)
			s.Require().NoError(db.WithContext(context.Background()).Exec("VACUUM pooler_rows").Error,
				"FailOpen without claims is global")
			s.Require().Error(db.WithContext(claimsFor(tenantName(1))).Exec("VACUUM pooler_rows").Error)
		})
	}
}

// Server-side prepared statements stay bounded by the statement cache
// capacity across many database/sql checkouts of the same connection.
func (s *PoolerSuite) TestPreparedStatementsStayBounded() {
	const capacity = 32
	dsn := withExecMode(s.direct, "cache_statement") + "&statement_cache_capacity=32"
	db := s.open(dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1, PreparedStatements: true}, false)
	ctx := claimsFor(tenantName(1))
	for i := range 300 {
		var v int64
		s.Require().NoError(db.WithContext(ctx).Raw(fmt.Sprintf("SELECT $1::int8 + %d", i), 1).Scan(&v).Error)
	}
	var n int64
	s.Require().NoError(db.WithContext(ctx).Raw("SELECT count(*) FROM pg_prepared_statements").Scan(&n).Error)
	s.LessOrEqual(n, int64(2*capacity+4), "server-side prepared statements must be bounded")
}

// A cancelled multi-statement Exec rolls back and leaves the connection
// reusable, with no idle-in-transaction backend.
func (s *PoolerSuite) TestCancelledMultiStatementExec() {
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		s.Run(target.name, func() {
			db := s.open(target.dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 1}, false)
			ctx, cancel := context.WithTimeout(claimsFor(tenantName(1)), 300*time.Millisecond)
			defer cancel()
			s.Require().
				Error(db.WithContext(ctx).Exec("UPDATE pooler_rows SET name = 'cancelled'; SELECT pg_sleep(3)").Error)
			var n int64
			s.Require().NoError(db.WithContext(claimsFor(tenantName(2))).Model(&poolerRow{}).Count(&n).Error)
			s.Equal(int64(poolerRowsPerTenant), n)
			s.Zero(s.countWhere("name = 'cancelled'"), "cancelled multi-statement must not commit")
		})
	}
}

// WithUnboundMatchAll restores the legacy policy (unbound = match-all) for
// rollouts that still run session-binding pods.
func (s *PoolerSuite) TestUnboundMatchAllOption() {
	admin := s.open(strings.Replace(s.direct, poolerAppUser+":"+poolerAppPass, poolerAdminUser+":"+poolerAdminPass, 1),
		nil, dialect.ConnectionOptions{MaxOpen: 1}, false)
	models := []tenancy.ModelInfo{{Table: "pooler_rows", TenantColumn: "tenant_id", PartitionColumn: "partition_id"}}
	s.Require().NoError(tenpg.New(tenpg.WithUnboundMatchAll(true)).Install(context.Background(), admin, models))
	defer func() { s.Require().NoError(tenpg.New().Install(context.Background(), admin, models)) }()

	db := s.open(s.direct, nil, dialect.ConnectionOptions{MaxOpen: 1}, false)
	var n int64
	s.Require().NoError(db.Model(&poolerRow{}).Count(&n).Error)
	s.Equal(int64(poolerTenants*poolerRowsPerTenant), n, "legacy policy: unbound is match-all")
}
