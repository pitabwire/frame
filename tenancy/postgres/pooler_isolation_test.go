package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

const saturationIterations = 60 // per tenant, per environment, per pool size

// Saturated pools hand released connections straight to waiting callers, and
// transaction poolers move every transaction to any backend. Every operation
// (Raw scan, Find, Count, Exec, transaction) must still see exactly its own
// tenant's rows, never another tenant's and never the empty-binding match-all.
func (s *PoolerSuite) TestSaturatedPoolsIsolateEveryOperation() {
	for _, env := range poolerEnvs() {
		for _, maxOpen := range []int{1, 2} {
			s.Run(fmt.Sprintf("%s/pool=%d", env.name, maxOpen), func() {
				db := s.open(env.dsn(s), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					env.options(maxOpen), env.gormPrepare)

				checked, violations, first := runSaturation(db)
				s.Equal(int64(poolerTenants*saturationIterations), checked)
				s.Zero(violations, "isolation violated: %v", first)
			})
		}
	}
}

func runSaturation(db *gorm.DB) (int64, int64, any) {
	var checked, violations atomic.Int64
	var first atomic.Value
	var wg sync.WaitGroup
	for t := range poolerTenants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tenant := tenantName(t)
			ctx := claimsFor(tenant)
			for i := range saturationIterations {
				if err := checkOperation(ctx, db, tenant, i); err != nil {
					violations.Add(1)
					first.CompareAndSwap(nil, err.Error())
				}
				checked.Add(1)
			}
		}()
	}
	wg.Wait()
	return checked.Load(), violations.Load(), first.Load()
}

// checkOperation runs one of several operation shapes as tenant and verifies
// it saw exactly that tenant's rows.
func checkOperation(ctx context.Context, db *gorm.DB, tenant string, i int) error {
	var tenants []string
	var err error
	switch i % 5 {
	case 0: // raw query, holds the connection briefly so others queue
		err = db.WithContext(ctx).Raw("SELECT tenant_id FROM pooler_rows, pg_sleep(0.001)").Scan(&tenants).Error
	case 1: // gorm Find
		var rows []poolerRow
		err = db.WithContext(ctx).Find(&rows).Error
		for _, r := range rows {
			tenants = append(tenants, r.TenantID)
		}
	case 2: // gorm Count
		var n int64
		if err = db.WithContext(ctx).Model(&poolerRow{}).Count(&n).Error; err == nil && n != poolerRowsPerTenant {
			return fmt.Errorf("%s counted %d rows", tenant, n)
		}
		return err
	case 3: // Exec: an UPDATE may only touch the caller's rows
		res := db.WithContext(ctx).Exec("UPDATE pooler_rows SET name = name")
		if res.Error == nil && res.RowsAffected != poolerRowsPerTenant {
			return fmt.Errorf("%s updated %d rows", tenant, res.RowsAffected)
		}
		return res.Error
	default: // explicit transaction with two statements
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if txErr := tx.Exec("SELECT pg_sleep(0.001)").Error; txErr != nil {
				return txErr
			}
			return tx.Raw("SELECT tenant_id FROM pooler_rows").Scan(&tenants).Error
		})
	}
	if err != nil {
		return fmt.Errorf("%s: %w", tenant, err)
	}
	if len(tenants) != poolerRowsPerTenant {
		return fmt.Errorf("%s saw %d rows (%v)", tenant, len(tenants), tenants)
	}
	for _, got := range tenants {
		if got != tenant {
			return fmt.Errorf("%s saw a row of %s", tenant, got)
		}
	}
	return nil
}

// Security-mode semantics are unchanged by transaction-scoped binding.
func (s *PoolerSuite) TestSecurityModeSemantics() {
	cases := []struct {
		name     string
		mode     tenancy.SecurityMode
		ctx      context.Context
		wantRows int
		wantErr  error
	}{
		{name: "fail-open without claims is match-all", mode: tenancy.ModeFailOpen,
			ctx: context.Background(), wantRows: poolerTenants * poolerRowsPerTenant},
		{
			name: "fail-open skip is match-all",
			mode: tenancy.ModeFailOpen,
			ctx: tenancy.WithClaims(
				context.Background(),
				&tenancy.Claims{Skip: true},
			),
			wantRows: poolerTenants * poolerRowsPerTenant,
		},
		{name: "fail-open with claims is scoped", mode: tenancy.ModeFailOpen,
			ctx: claimsFor(tenantName(1)), wantRows: poolerRowsPerTenant},
		{name: "hybrid without claims is rejected", mode: tenancy.ModeHybrid,
			ctx: context.Background(), wantErr: tenancy.ErrClaimsRequired},
		{
			name: "fail-closed skip is rejected",
			mode: tenancy.ModeFailClosed,
			ctx: tenancy.WithClaims(
				context.Background(),
				&tenancy.Claims{Skip: true},
			),
			wantErr: tenancy.ErrSkipNotPermitted,
		},
		{name: "fail-closed scoped principal", mode: tenancy.ModeFailClosed,
			ctx: tenancy.WithSystemPrincipal(context.Background(),
				tenancy.SystemPrincipal{ServiceName: "job", TenantID: tenantName(2), PartitionIDs: []string{"p"}}),
			wantRows: poolerRowsPerTenant},
		{name: "fail-closed unlisted global principal is rejected", mode: tenancy.ModeFailClosed,
			ctx: tenancy.WithSystemPrincipal(context.Background(),
				tenancy.SystemPrincipal{ServiceName: "job", AllowGlobal: true}), wantErr: tenancy.ErrAllowGlobalDenied},
		{name: "framework migration is global", mode: tenancy.ModeFailClosed,
			ctx: tenancy.WithFrameworkMigration(context.Background()), wantRows: poolerTenants * poolerRowsPerTenant},
	}
	for _, env := range poolerEnvs() {
		for _, tc := range cases {
			s.Run(env.name+"/"+tc.name, func() {
				db := s.open(env.dsn(s), tenpg.New(tenpg.WithSecurityMode(tc.mode)),
					env.options(2), false)
				var n int64
				err := db.WithContext(tc.ctx).Model(&poolerRow{}).Count(&n).Error
				if tc.wantErr != nil {
					s.Require().ErrorIs(err, tc.wantErr)
					return
				}
				s.Require().NoError(err)
				s.Equal(int64(tc.wantRows), n)
			})
		}
	}
}

// A transaction runs under one binding. A statement inside it that resolves
// different claims is rejected rather than run under the outer binding.
func (s *PoolerSuite) TestTransactionRejectsDifferentClaims() {
	db := s.open(s.txnPooler, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 2}, false)
	err := db.WithContext(claimsFor(tenantName(0))).Transaction(func(tx *gorm.DB) error {
		var n int64
		if txErr := tx.Model(&poolerRow{}).Count(&n).Error; txErr != nil {
			return txErr
		}
		return tx.WithContext(claimsFor(tenantName(1))).Model(&poolerRow{}).Count(&n).Error
	})
	s.Require().ErrorIs(err, dialectpg.ErrBindingChangedInTransaction)

	// Nested (savepoint) transactions reuse the outer binding.
	var inner int64
	s.Require().NoError(db.WithContext(claimsFor(tenantName(3))).Transaction(func(tx *gorm.DB) error {
		return tx.Transaction(func(nested *gorm.DB) error {
			return nested.Model(&poolerRow{}).Count(&inner).Error
		})
	}))
	s.Equal(int64(poolerRowsPerTenant), inner)
}

// A transaction opened with raw BEGIN (bypassing database/sql BeginTx) is
// bound by its first statement.
func (s *PoolerSuite) TestRawBeginIsBound() {
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 2}, false)
	sqlDB, err := db.DB()
	s.Require().NoError(err)
	ctx := claimsFor(tenantName(4))
	conn, err := sqlDB.Conn(ctx)
	s.Require().NoError(err)
	defer conn.Close()

	_, err = conn.ExecContext(ctx, "BEGIN")
	s.Require().NoError(err)
	var n int64
	s.Require().NoError(conn.QueryRowContext(ctx, "SELECT count(*) FROM pooler_rows").Scan(&n))
	s.Equal(int64(poolerRowsPerTenant), n)
	_, err = conn.ExecContext(ctx, "COMMIT")
	s.Require().NoError(err)

	// After COMMIT nothing is left on the session.
	var leftover *string
	s.Require().NoError(conn.QueryRowContext(tenancy.WithFrameworkMigration(context.Background()),
		"SELECT nullif(current_setting('app.tenant_id', true), '')").Scan(&leftover))
	s.Nil(leftover, "transaction-local binding must not survive the transaction")
}

// Writes are checked by RLS too, and a failed statement does not leave the
// binding (or an aborted transaction) behind.
func (s *PoolerSuite) TestWritesAndErrors() {
	db := s.open(s.txnPooler, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1}, false)
	ctx := claimsFor(tenantName(5))

	err := db.WithContext(ctx).
		Exec("INSERT INTO pooler_rows (tenant_id, partition_id, name) VALUES ('tenant-6', 'p', 'x')").
		Error
	s.Require().Error(err, "RLS WITH CHECK rejects writing another tenant's row")

	s.Require().Error(db.WithContext(ctx).Exec("SELECT * FROM no_such_table").Error)
	var n int64
	s.Require().NoError(db.WithContext(ctx).Model(&poolerRow{}).Count(&n).Error)
	s.Equal(int64(poolerRowsPerTenant), n)

	errRollback := errors.New("rollback")
	s.Require().ErrorIs(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if txErr := tx.Create(&poolerRow{TenantID: tenantName(5), PartitionID: "p", Name: "tmp"}).Error; txErr != nil {
			return txErr
		}
		return errRollback
	}), errRollback)
	s.Require().NoError(db.WithContext(ctx).Model(&poolerRow{}).Count(&n).Error)
	s.Equal(int64(poolerRowsPerTenant), n, "rolled-back insert is gone")
}

// gorm PrepareStmt sends explicit named prepared statements. They are
// executed through the binding-aware path (also behind PgBouncer
// transaction mode with max_prepared_statements, and with the simple
// protocol, where the statement text is sent instead of its name).
func (s *PoolerSuite) TestGormPreparedStatementsAreBound() {
	envs := []poolerEnv{
		{name: "direct", dsn: func(s *PoolerSuite) string { return s.direct }, prepared: true},
		{name: "pgbouncer-transaction", dsn: func(s *PoolerSuite) string { return s.txnPooler }, prepared: true},
		{name: "pgbouncer-transaction/simple", dsn: func(s *PoolerSuite) string { return s.txnPooler }, simple: true},
	}
	for _, env := range envs {
		s.Run(env.name, func() {
			db := s.open(env.dsn(s), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)), env.options(4), true)
			for i := range 200 {
				tenant := tenantName(i % poolerTenants)
				s.Require().NoError(checkOperation(claimsFor(tenant), db, tenant, i))
			}
		})
	}
}
