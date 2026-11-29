package datastore_test

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"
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

// badModel satisfies BaseModelI but is not a struct, so gorm cannot parse it.
type badModel string

func (b badModel) GetID() string    { return string(b) }
func (b badModel) GetVersion() uint { return 0 }

// A model gorm cannot parse is a programming error; construction must say so instead of
// returning a repository with no table name and no columns.
func TestNewBaseRepositoryRejectsUnparsableModel(t *testing.T) {
	ctx := context.Background()
	empty := pool.NewPool(ctx)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		datastore.NewBaseRepository[badModel](ctx, empty, nil, func() badModel { return "" })
	}()

	err, ok := recovered.(error)
	require.True(t, ok, "construction must panic with an error, got %v", recovered)
	require.ErrorIs(t, err, schema.ErrUnsupportedDataType)
	require.Contains(t, err.Error(), "datastore: cannot parse model datastore_test.badModel")
}
