package frame_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
)

type remigrateOrder struct {
	data.BaseModel

	Ref string
}

func (remigrateOrder) TableName() string { return "remigrate_orders" }

type remigrateInvoice struct {
	data.BaseModel

	Amount int64
}

func (remigrateInvoice) TableName() string { return "remigrate_invoices" }

// A deploy re-runs Migrate while traffic is live. With readers holding
// ACCESS SHARE on every enrolled table, the re-run must finish without
// waiting for a table lock and leave every policy exactly as it was.
func (s *DatastoreOptionsTestSuite) TestRemigrateDoesNotBlockLiveReaders() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		dsn := dep.ByIsDatabase(t.Context()).GetDS(t.Context()).String()
		migrationsDir := t.TempDir()
		models := []any{&remigrateOrder{}, &remigrateInvoice{}}

		ctx, svc := frame.NewService(
			frame.WithName("remigrate-live-readers"),
			frametests.WithNoopDriver(),
			frame.WithDatastore(pool.WithConnection(dsn, false)),
		)
		t.Cleanup(func() { svc.Stop(ctx) })
		require.Empty(t, svc.GetStartupErrors())
		dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)

		require.NoError(t, svc.DatastoreManager().Migrate(ctx, dbPool, migrationsDir, models...))
		before := policySnapshot(t, dsn)
		require.Len(t, before, 2, "both tables are enrolled")

		reader, err := pgx.Connect(t.Context(), dsn)
		require.NoError(t, err)
		defer reader.Close(context.Background())
		tx, err := reader.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(t.Context(), "SELECT count(*) FROM remigrate_orders, remigrate_invoices")
		require.NoError(t, err)

		migrateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		require.NoError(t, svc.DatastoreManager().Migrate(migrateCtx, dbPool, migrationsDir, models...),
			"re-migrate must not wait for locks held by live readers")
		require.Equal(t, before, policySnapshot(t, dsn), "policies must be left untouched")
	})
}

// policySnapshot returns, per remigrate_* table, its RLS flags and the
// identity and row version of its tenancy policy.
func policySnapshot(t *testing.T, dsn string) map[string]string {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	rows, err := conn.Query(t.Context(), `
		SELECT c.relname,
		       c.relrowsecurity::text || c.relforcerowsecurity::text || p.oid::text || '/' || p.xmin::text
		FROM pg_class c
		JOIN pg_policy p ON p.polrelid = c.oid AND p.polname = 'app_tenancy_isolation'
		WHERE c.relname LIKE 'remigrate_%' AND c.relkind = 'r'`)
	require.NoError(t, err)
	out := map[string]string{}
	for rows.Next() {
		var name, state string
		require.NoError(t, rows.Scan(&name, &state))
		out[name] = state
	}
	require.NoError(t, rows.Err())
	return out
}
