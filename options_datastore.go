package frame

import (
	"context"

	"github.com/pitabwire/util"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/manager"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
)

// WithDatastoreManager creates and initializes a datastore manager with the given options.
// This is the low-level function that should rarely be called directly - use WithDatastore instead.
func WithDatastoreManager() Option {
	return func(ctx context.Context, s *Service) {
		s.registerPlugin("datastore")

		if s.datastoreManager == nil {
			var err error
			s.datastoreManager, err = manager.NewManager(ctx)
			if err != nil {
				s.AddStartupError(err)
				return
			}

			// Register cleanup method
			s.AddCleanupMethod(func(_ context.Context) {
				if s.datastoreManager != nil {
					s.datastoreManager.Close(ctx)
				}
			})
		}
	}
}

// WithDatastoreConnection Option method to store a connection that will be utilized when connecting to the database.
func WithDatastoreConnection(postgresqlConnection string, readOnly bool) Option {
	return WithDatastoreConnectionWithName(datastore.DefaultPoolName, postgresqlConnection, readOnly)
}

func WithDatastoreConnectionWithName(
	name string,
	postgresqlConnection string,
	readOnly bool,
	opts ...pool.Option,
) Option {
	return WithDatastoreConnectionWithOptions(
		name,
		append(opts, pool.WithConnection(postgresqlConnection, readOnly))...)
}

func WithDatastoreConnectionWithOptions(name string, opts ...pool.Option) Option {
	return func(ctx context.Context, s *Service) {
		// First ensure the manager exists
		dbManager := WithDatastoreManager()
		dbManager(ctx, s)

		dbPool := s.datastoreManager.GetPool(ctx, name)
		if dbPool == nil {
			// Forward all opts so adapter/provider overrides reach NewPool —
			// NewPool reads DialectAdapter and TenancyProvider, ignores the rest.
			dbPool = pool.NewPool(ctx, opts...)
			s.datastoreManager.AddPool(ctx, name, dbPool)
		}

		err := dbPool.AddConnection(ctx, opts...)
		if err != nil {
			s.AddStartupError(err)
		}
	}
}

// datastoreOptsFromConfig reads datastore-related configuration from the service
// and returns enriched pool options and whether migration should run.
//
// Settings from the configuration come first, so options passed to
// WithDatastore override them. Connections are additive: the configured
// DSNs are added after any passed explicitly.
func datastoreOptsFromConfig(s *Service, opts []pool.Option) ([]pool.Option, bool) {
	var cfgOpts []pool.Option
	var connectionSlice []pool.Connection
	doMigrate := false

	traceCfg, ok := s.Config().(config.ConfigurationDatabaseTracing)
	if ok {
		cfgOpts = append(cfgOpts, pool.WithTraceConfig(traceCfg))
	}

	cfg, ok := s.Config().(config.ConfigurationDatabase)
	if ok {
		for _, primaryDBURL := range cfg.GetDatabasePrimaryHostURL() {
			connectionSlice = append(connectionSlice, pool.Connection{DSN: primaryDBURL, ReadOnly: false})
		}
		for _, replicaDBURL := range cfg.GetDatabaseReplicaHostURL() {
			connectionSlice = append(connectionSlice, pool.Connection{DSN: replicaDBURL, ReadOnly: true})
		}
		cfgOpts = append(cfgOpts,
			pool.WithPreferSimpleProtocol(cfg.PreferSimpleProtocol()),
			pool.WithSkipDefaultTransaction(cfg.SkipDefaultTransaction()),
		)
		if cfg.GetMaxOpenConnections() > 0 {
			cfgOpts = append(cfgOpts, pool.WithMaxOpen(cfg.GetMaxOpenConnections()))
		}
		// MaxIdle is intentionally not forwarded — the adapter forces idle=0
		// for tenancy hook correctness. See pool.WithMaxIdle's doc comment.
		if cfg.GetMaxConnectionLifeTimeInSeconds() > 0 {
			cfgOpts = append(cfgOpts, pool.WithMaxLifetime(cfg.GetMaxConnectionLifeTimeInSeconds()))
		}
		doMigrate = cfg.DoDatabaseMigrate()
	}

	enriched := make([]pool.Option, 0, len(cfgOpts)+len(opts)+1)
	enriched = append(enriched, cfgOpts...)
	enriched = append(enriched, opts...)
	enriched = append(enriched, pool.WithConnections(connectionSlice))
	return enriched, doMigrate
}

// needMigrationPool is true when the process will run schema migrate steps:
// legacy DO_MIGRATION / argv migrate, or the setup plan (argv setup / DO_SETUP)
// which includes setup.NameMigrate among registered steps.
func needMigrationPool(s *Service, doMigrateFlag bool) bool {
	if doMigrateFlag {
		return true
	}
	return IsSetupMode(s.Config())
}

func WithDatastore(opts ...pool.Option) Option {
	return func(ctx context.Context, s *Service) {
		enrichedOpts, doMigrate := datastoreOptsFromConfig(s, opts)

		mode := resolveTenancySecurityMode(s)
		s.tenancySecurityMode = mode
		configureTenancyProvider(ctx, s, mode)

		enrichedOpts = append(enrichedOpts, pool.WithTenancyProvider(s.tenancyProvider))

		dbManager := WithDatastoreManager()
		dbManager(ctx, s)

		dbConnectionOpts := WithDatastoreConnectionWithOptions(datastore.DefaultPoolName, enrichedOpts...)
		dbConnectionOpts(ctx, s)

		if needMigrationPool(s, doMigrate) {
			enrichedOpts = append(enrichedOpts, pool.WithPreparedStatements(false))
			migrationOpts := WithDatastoreConnectionWithOptions(datastore.DefaultMigrationPoolName, enrichedOpts...)
			migrationOpts(ctx, s)
		}

		registerTenancyArmingCheck(s, mode)
	}
}

func configureTenancyProvider(ctx context.Context, s *Service, mode tenancy.SecurityMode) {
	// Default to Postgres-RLS only if WithTenancyProvider was never called.
	// WithTenancyProvider(nil) explicitly disables enforcement.
	if !s.tenancyProviderSet {
		s.tenancyProvider = tenpg.New(
			tenpg.WithSecurityMode(mode),
			tenpg.WithAllowGlobalServices(s.allowGlobalServices...),
			tenpg.WithEnrollmentStrict(s.enrollmentStrict),
		)
		return
	}
	if s.tenancyProvider == nil {
		return
	}
	if ma, ok := s.tenancyProvider.(tenancy.ModeAware); ok {
		ma.SetSecurityMode(mode)
	} else {
		util.Log(ctx).Warn("tenancy provider does not implement ModeAware; security mode ignored")
	}
	if aa, ok := s.tenancyProvider.(tenancy.AllowGlobalAware); ok {
		aa.SetAllowGlobalServices(s.allowGlobalServices...)
	}
	if es, ok := s.tenancyProvider.(interface{ SetEnrollmentStrict(bool) }); ok {
		es.SetEnrollmentStrict(s.enrollmentStrict)
	}
}

func registerTenancyArmingCheck(s *Service, mode tenancy.SecurityMode) {
	arming := mode.IsSecure()
	if s.tenancyArmingCheck != nil {
		arming = *s.tenancyArmingCheck
	}
	if !arming || s.tenancyProvider == nil {
		return
	}
	appDB := func(readOnly bool) func(context.Context) *gorm.DB {
		return func(checkCtx context.Context) *gorm.DB {
			if s.datastoreManager == nil {
				return nil
			}
			p := s.datastoreManager.GetPool(checkCtx, datastore.DefaultPoolName)
			if p == nil {
				return nil
			}
			return p.DB(checkCtx, readOnly)
		}
	}
	s.AddHealthCheck(&tenpg.ArmingCheck{DB: appDB(true)})
}

// WithTenancyProvider overrides the default Postgres-RLS tenancy
// provider that WithDatastore wires by default. Pass nil to disable
// tenancy enforcement entirely (useful for tests).
//
// May be passed before or after WithDatastore in the option list —
// WithDatastore resolves s.tenancyProvider at construction time, and
// the resolved provider flows through to pool.NewPool via opts.
func WithTenancyProvider(prov tenancy.Provider) Option {
	return func(_ context.Context, s *Service) {
		s.tenancyProvider = prov
		s.tenancyProviderSet = true
	}
}

// DatastoreManager returns the service's datastore manager.
func (s *Service) DatastoreManager() datastore.Manager {
	return s.datastoreManager
}

// TenancyProvider returns the tenancy provider wired for the default
// pool. Used by tests and diagnostics. May be nil when tenancy has
// been explicitly disabled via WithTenancyProvider(nil).
func (s *Service) TenancyProvider() tenancy.Provider {
	return s.tenancyProvider
}
