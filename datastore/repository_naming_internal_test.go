package datastore

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/utils/tests"
)

type modelWithAVeryLongTypeNameThatGoesPastTheSixtyFourCharacterIdentifierLimit struct {
	data.BaseModel
}

// Without a connection the model is parsed with gorm's default naming strategy
// (IdentifierMaxLength 64, as gorm.Open sets it), so the table name and columns match
// what a connected repository would use.
func TestNewBaseRepositoryWithoutConnectionMatchesGormNaming(t *testing.T) {
	type model = modelWithAVeryLongTypeNameThatGoesPastTheSixtyFourCharacterIdentifierLimit
	ctx := context.Background()

	db, err := gorm.Open(tests.DummyDialector{}, &gorm.Config{})
	require.NoError(t, err)
	stmt := &gorm.Statement{DB: db}
	require.NoError(t, stmt.Parse(&model{}))

	repo := NewBaseRepository[*model](ctx, pool.NewPool(ctx), nil, func() *model { return &model{} })
	got := repo.(*baseRepository[*model])
	require.Equal(t, stmt.Schema.Table, got.tableName)
	for _, field := range stmt.Schema.Fields {
		require.Contains(t, got.allowedFields, field.DBName)
	}
}
