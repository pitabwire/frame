package pool

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
)

// createConnection asks the adapter to open a *gorm.DB. The adapter
// owns all driver-specific concerns (DSN parsing, pgxpool tuning,
// otel wiring, hook attachment). Returns the gorm DB plus a close
// function the pool must invoke on shutdown.
func (s *pool) createConnection(ctx context.Context, dsn string, poolOpts *Options) (*gorm.DB, func() error, error) {
	cleanDSN, err := s.adapter.NormalizeDSN(dsn)
	if err != nil {
		return nil, nil, err
	}

	dialector, _, closeFn, err := s.adapter.OpenConnection(ctx, cleanDSN, dialect.ConnectionOptions{
		MaxOpen:                poolOpts.MaxOpen,
		MaxLifetime:            poolOpts.MaxLifetime,
		PreferSimpleProtocol:   poolOpts.PreferSimpleProtocol,
		SkipDefaultTransaction: poolOpts.SkipDefaultTransaction,
		InsertBatchSize:        poolOpts.InsertBatchSize,
		PreparedStatements:     poolOpts.PreparedStatements,
	})
	if err != nil {
		return nil, nil, err
	}

	gormDB, err := gorm.Open(dialector, &gorm.Config{
		Logger:                 datastoreLogger(ctx, poolOpts.TraceConfig),
		SkipDefaultTransaction: poolOpts.SkipDefaultTransaction,
		// Statement caching is left to the driver (pgx caches per
		// connection, see QueryExecMode). gorm's PrepareStmt keeps a
		// pool-wide cache whose entries are prepared on whichever
		// connection the pool hands out: under saturation a transaction
		// holding a connection waits for an in-flight prepare that is
		// itself waiting for a connection, deadlocking the pool.
		PrepareStmt:     false,
		CreateBatchSize: poolOpts.InsertBatchSize,
		// gorm's own ping carries no context, so the tenancy acquire hook
		// would see no claims and Hybrid / FailClosed would reject it.
		DisableAutomaticPing: true,
	})
	if err != nil {
		_ = closeFn()
		return nil, nil, fmt.Errorf("failed to open GORM connection: %w", err)
	}

	if err = pingDB(ctx, gormDB); err != nil {
		_ = closeFn()
		return nil, nil, fmt.Errorf("failed to open GORM connection: %w", err)
	}
	return gormDB, closeFn, nil
}

// pingDB verifies connectivity under the sentinel probe scope, which every
// tenancy SecurityMode accepts and which sees no tenant data.
func pingDB(ctx context.Context, db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(tenancy.WithProbeScope(ctx, "pool ping"))
}
