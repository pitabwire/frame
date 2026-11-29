package pool_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/pitabwire/frame/v3/tests"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"gorm.io/gorm"
)

type SaturationTestSuite struct {
	tests.BaseTestSuite
}

func TestSaturationSuite(t *testing.T) {
	suite.Run(t, &SaturationTestSuite{})
}

// TestSaturatedPoolWithTransactionsDoesNotDeadlock drives far more
// goroutines than the pool has connections, mixing transactional and
// plain queries over many distinct statements. With gorm's PrepareStmt
// enabled this deadlocks: a plain query registers an in-flight statement
// and then waits for a pool connection, while every connection is held by
// a transaction blocked waiting for that same statement to finish
// preparing.
func (s *SaturationTestSuite) TestSaturatedPoolWithTransactionsDoesNotDeadlock() {
	cases := []saturationCase{
		{"default simple protocol", true, true, false},
		{"extended protocol with statement cache", false, true, false},
		{"extended protocol without statement cache", false, false, false},
		{"default tenancy simple protocol", true, true, true},
		{"default tenancy extended protocol with statement cache", false, true, true},
		{"default tenancy extended protocol without statement cache", false, false, true},
	}

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				runSaturationCase(t, dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String(), tc)
			})
		}
	})
}

type saturationCase struct {
	name                 string
	preferSimpleProtocol bool
	preparedStatements   bool
	// defaultTenancy keeps the pool's default Postgres-RLS provider and runs
	// every worker under tenant claims, so each connection acquire and
	// transaction also carries the tenancy binding.
	defaultTenancy bool
}

func runSaturationCase(t *testing.T, dsn string, tc saturationCase) {
	const (
		maxOpen       = 10
		workers       = 300
		distinctStmts = 40
		deadline      = 30 * time.Second
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var poolOpts []pool.Option
	if !tc.defaultTenancy {
		poolOpts = append(poolOpts, pool.WithTenancyProvider(nil))
	}
	p := pool.NewPool(ctx, poolOpts...)
	require.NoError(t, p.AddConnection(ctx,
		pool.WithConnection(dsn, false),
		pool.WithMaxOpen(maxOpen),
		pool.WithPreferSimpleProtocol(tc.preferSimpleProtocol),
		pool.WithPreparedStatements(tc.preparedStatements),
	))
	defer p.Close(context.Background())

	db := p.DB(ctx, false)
	_, cached := db.ConnPool.(*gorm.PreparedStmtDB)
	require.False(t, cached, "gorm's pool-wide prepared statement cache must stay disabled")

	workCtx, wantTenant := ctx, ""
	if tc.defaultTenancy {
		wantTenant = boundTenant
		workCtx = tenancy.WithClaims(ctx, &tenancy.Claims{
			TenantID: boundTenant, PartitionIDs: []string{"partition-a"},
		})
	}

	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- runWorker(workCtx, db, i, distinctStmts, wantTenant)
		}(i)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(deadline):
		cancel()
		<-done
		t.Fatalf("pool of %d deadlocked under %d concurrent workers mixing transactions and plain queries",
			maxOpen, workers)
	}

	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

const boundTenant = "tenant-a"

func runWorker(ctx context.Context, db *gorm.DB, i, distinctStmts int, wantTenant string) error {
	query := func(n int) string { return fmt.Sprintf("SELECT $1::int + %d", n) }
	var out int

	if i%2 == 0 {
		return db.WithContext(ctx).Raw(query(i%distinctStmts), i).Scan(&out).Error
	}

	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(query(i%distinctStmts), i).Scan(&out).Error; err != nil {
			return err
		}
		if err := tx.Raw(query((i+1)%distinctStmts), i).Scan(&out).Error; err != nil {
			return err
		}
		var tenant string
		if err := tx.Raw("SELECT COALESCE(current_setting('app.tenant_id', true), '')").
			Scan(&tenant).
			Error; err != nil {
			return err
		}
		if tenant != wantTenant {
			return fmt.Errorf("transaction bound to tenant %q, want %q", tenant, wantTenant)
		}
		return nil
	})
}
