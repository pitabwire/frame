package pool_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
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
	const (
		maxOpen       = 10
		workers       = 300
		distinctStmts = 40
		deadline      = 30 * time.Second
	)

	cases := []struct {
		name                 string
		preferSimpleProtocol bool
		preparedStatements   bool
	}{
		{"default simple protocol", true, true},
		{"extended protocol with statement cache", false, true},
		{"extended protocol without statement cache", false, false},
	}

	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				dsn := dep.ByIsDatabase(ctx).GetDS(ctx).String()
				p := pool.NewPool(ctx, pool.WithTenancyProvider(nil))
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

				errs := make(chan error, workers)
				var wg sync.WaitGroup
				for i := range workers {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						errs <- runWorker(ctx, db, i, distinctStmts)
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
			})
		}
	})
}

func runWorker(ctx context.Context, db *gorm.DB, i, distinctStmts int) error {
	query := func(n int) string { return fmt.Sprintf("SELECT $1::int + %d", n) }
	var out int

	if i%2 == 0 {
		return db.WithContext(ctx).Raw(query(i%distinctStmts), i).Scan(&out).Error
	}

	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(query(i%distinctStmts), i).Scan(&out).Error; err != nil {
			return err
		}
		return tx.Raw(query((i+1)%distinctStmts), i).Scan(&out).Error
	})
}
