package datastore_test

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/stretchr/testify/require"
)

// A pool whose connection failed at startup holds no database. Building a repository
// on it must not panic: the service reports the startup error instead of crashing
// while wiring its repositories.
func TestNewBaseRepositoryOnPoolWithoutConnection(t *testing.T) {
	ctx := context.Background()
	empty := pool.NewPool(ctx)
	require.Nil(t, empty.DB(ctx, true), "precondition: the pool has no connection")

	var repo datastore.BaseRepository[*TestEntity]
	require.NotPanics(t, func() {
		repo = datastore.NewBaseRepository[*TestEntity](ctx, empty, nil, func() *TestEntity { return &TestEntity{} })
	})

	require.NoError(t, repo.IsFieldAllowed("name"), "columns come from the model, not the connection")
	require.NoError(t, repo.IsFieldAllowed("searchable"))
	require.Error(t, repo.IsFieldAllowed("not_a_column"))
}
