package postgres_test

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
)

// The migration lock must exclude a second migrator and be fully released
// in every connection setup, including transaction-mode PgBouncer, where
// consecutive statements from one client can run on different server
// sessions (#726).
func (s *PoolerSuite) TestMigrationLockAcrossPoolers() {
	const lockID int64 = 726_000_001
	for _, env := range poolerEnvs() {
		s.Run(env.name, func() {
			t := s.T()
			lockCtx := tenancy.WithFrameworkMigration(t.Context())
			first, firstDB := s.openAdapter(env.dsn(s), env.options(4))
			second, secondDB := s.openAdapter(env.dsn(s), env.options(4))

			held, err := first.AdvisoryLock(lockCtx, firstDB, lockID)
			require.NoError(t, err)
			// Released before the pools close, even when an assertion fails.
			release := sync.OnceFunc(held)
			t.Cleanup(release)
			require.Equal(t, 1, s.advisoryLockHolders(lockID))

			waitCtx, cancel := context.WithTimeout(lockCtx, 1500*time.Millisecond)
			stolen, err := second.AdvisoryLock(waitCtx, secondDB, lockID)
			cancel()
			if stolen != nil {
				t.Cleanup(stolen)
			}
			require.ErrorIs(t, err, context.DeadlineExceeded, "a second migrator must not get a held lock")

			release()
			require.Eventually(t, func() bool { return s.advisoryLockHolders(lockID) == 0 },
				2*time.Second, 20*time.Millisecond, "release must leave no server session holding the lock")

			takeCtx, cancel := context.WithTimeout(lockCtx, 5*time.Second)
			defer cancel()
			again, err := second.AdvisoryLock(takeCtx, secondDB, lockID)
			require.NoError(t, err, "the lock must be free once released")
			again()
			require.Eventually(t, func() bool { return s.advisoryLockHolders(lockID) == 0 },
				2*time.Second, 20*time.Millisecond)
		})
	}
}

// openAdapter opens dsn through a hybrid-mode adapter and returns both.
func (s *PoolerSuite) openAdapter(dsn string, opts dialect.ConnectionOptions) (*dialectpg.Adapter, *gorm.DB) {
	adapter := dialectpg.New()
	s.Require().NoError(tenpg.New(tenpg.WithSecurityMode(tenancy.ModeHybrid)).WireAdapter(adapter))
	dialector, _, closeFn, err := adapter.OpenConnection(s.T().Context(), dsn, opts)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = closeFn() })
	db, err := gorm.Open(dialector, &gorm.Config{DisableAutomaticPing: true})
	s.Require().NoError(err)
	return adapter, db
}

// advisoryLockHolders counts server sessions holding the bigint key,
// checked directly against Postgres.
func (s *PoolerSuite) advisoryLockHolders(key int64) int {
	conn, err := pgx.Connect(s.T().Context(), s.direct)
	s.Require().NoError(err)
	defer conn.Close(context.Background())
	var n int
	s.Require().NoError(conn.QueryRow(s.T().Context(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 1
		  AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid`, key).Scan(&n))
	return n
}

// The transaction holding the migration lock must not hold a snapshot: a
// pinned backend_xmin makes CREATE INDEX CONCURRENTLY anywhere in the
// database wait for the whole migration, and holds back VACUUM. That
// includes servers whose default isolation takes one snapshot per
// transaction (REPEATABLE READ, SERIALIZABLE).
func (s *PoolerSuite) TestMigrationLockHoldsNoSnapshot() {
	const lockID int64 = 726_000_002
	envs := append(poolerEnvs(), poolerEnv{
		name: "direct/serializable-default",
		dsn:  func(s *PoolerSuite) string { return s.serializableRoleDSN() },
	})
	for i, env := range envs {
		s.Run(env.name, func() {
			t := s.T()
			lockCtx := tenancy.WithFrameworkMigration(t.Context())
			adapter, db := s.openAdapter(env.dsn(s), env.options(4))

			held, err := adapter.AdvisoryLock(lockCtx, db, lockID)
			require.NoError(t, err)
			t.Cleanup(sync.OnceFunc(held))

			admin, err := pgx.Connect(t.Context(), s.admin)
			require.NoError(t, err)
			defer admin.Close(context.Background())

			var withSnapshot int
			require.NoError(t, admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity a
				JOIN pg_locks l ON l.pid = a.pid
				WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
				  AND l.classid = ($1::bigint >> 32)::oid AND l.objid = ($1::bigint & 4294967295)::oid
				  AND a.backend_xmin IS NOT NULL`, lockID).Scan(&withSnapshot))
			require.Zero(t, withSnapshot, "the lock holder must not pin a snapshot (backend_xmin)")

			index := fmt.Sprintf("pooler_rows_lock_cic_%d", i)
			cicCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err = admin.Exec(cicCtx, "CREATE INDEX CONCURRENTLY "+index+" ON pooler_rows (name)")
			require.NoError(t, err, "CREATE INDEX CONCURRENTLY must not wait on the lock holder")
			_, err = admin.Exec(t.Context(), "DROP INDEX "+index)
			require.NoError(t, err)
		})
	}
}

// serializableRoleDSN returns a direct DSN for a login role whose
// transactions default to SERIALIZABLE (one snapshot per transaction).
func (s *PoolerSuite) serializableRoleDSN() string {
	const role, password = "app_serializable", "app-serializable-pw"
	admin, err := pgx.Connect(s.T().Context(), s.admin)
	s.Require().NoError(err)
	defer admin.Close(context.Background())
	_, err = admin.Exec(s.T().Context(), `DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+role+`') THEN
			CREATE ROLE `+role+` LOGIN PASSWORD '`+password+`' NOSUPERUSER NOBYPASSRLS;
		END IF;
	END $$;
	ALTER ROLE `+role+` SET default_transaction_isolation = 'serializable';`)
	s.Require().NoError(err)

	u, err := url.Parse(s.direct)
	s.Require().NoError(err)
	u.User = url.UserPassword(role, password)
	return u.String()
}
