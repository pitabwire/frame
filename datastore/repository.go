package datastore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"

	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"
)

// BaseRepository provides generic CRUD operations for any model type.
// T is the model type (e.g., *models.Room).
type BaseRepository[T any] interface {
	Pool() pool.Pool
	WorkManager() workerpool.Manager
	GetByID(ctx context.Context, id string) (T, error)
	GetLastestBy(ctx context.Context, properties map[string]any) (T, error)
	GetAllBy(ctx context.Context, properties map[string]any, offset, limit int) ([]T, error)
	Search(ctx context.Context, query *data.SearchQuery) (workerpool.JobResultPipe[[]T], error)
	Count(ctx context.Context) (int64, error)
	CountBy(ctx context.Context, properties map[string]any) (int64, error)
	Create(ctx context.Context, entity T) error
	BatchSize() int
	BulkCreate(ctx context.Context, entities []T) error
	FieldsImmutable() []string
	FieldsAllowed() map[string]struct{}
	ExtendFieldsAllowed(fields ...string)
	IsFieldAllowed(column string) error
	Update(ctx context.Context, entity T, affectedFields ...string) (int64, error)
	BulkUpdate(ctx context.Context, entityIDs []string, params map[string]any) (int64, error)
	Delete(ctx context.Context, id string) error
	DeleteBatch(ctx context.Context, ids []string) error
}

// BaseRepositoryOption configures optional behaviour on NewBaseRepository.
type BaseRepositoryOption func(*baseRepositoryConfig)

type baseRepositoryConfig struct {
	// bulkCreateConflictColumns is the explicit ON CONFLICT target used by
	// BulkCreate. Empty means "bare ON CONFLICT DO NOTHING" — portable across
	// plain-PK and composite-PK (hypertable) tables. Set this when the caller
	// depends on conflict inference against a specific unique index, e.g.
	// (id, created_at) for hypertables or a domain-unique column.
	bulkCreateConflictColumns []clause.Column
}

// WithBulkCreateConflictColumns sets the ON CONFLICT target columns for
// BulkCreate. Columns must match an existing unique index on the target
// table, otherwise Postgres rejects the insert.
func WithBulkCreateConflictColumns(columns ...string) BaseRepositoryOption {
	return func(c *baseRepositoryConfig) {
		c.bulkCreateConflictColumns = c.bulkCreateConflictColumns[:0]
		for _, col := range columns {
			c.bulkCreateConflictColumns = append(c.bulkCreateConflictColumns, clause.Column{Name: col})
		}
	}
}

// baseRepository is the concrete implementation of BaseRepository.
type baseRepository[T data.BaseModelI] struct {
	dbPool  pool.Pool
	workMan workerpool.Manager
	// modelFactory creates a new instance of T for queries
	modelFactory func() T
	// tableName caches the table name to avoid repeated reflection
	tableName string

	batchSize       int
	immutableFields []string

	// allowedFields whitelist for safe column access (set during initialization)
	allowedFields map[string]struct{}

	// bulkCreateConflictColumns is the optional explicit ON CONFLICT target
	// for BulkCreate. See WithBulkCreateConflictColumns.
	bulkCreateConflictColumns []clause.Column
}

// NewBaseRepository creates a new base repository instance.
// modelFactory should return a pointer to a new model instance (e.g., func() *models.Room { return &models.Room{} }).
// gormIdentifierMaxLength is the identifier limit gorm.Open sets on its default naming.
const gormIdentifierMaxLength = 64

func NewBaseRepository[T data.BaseModelI](
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
	modelFactory func() T,
	opts ...BaseRepositoryOption,
) BaseRepository[T] {
	cfg := &baseRepositoryConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	repo := &baseRepository[T]{
		dbPool:       dbPool,
		workMan:      workMan,
		modelFactory: modelFactory,
		batchSize:    751, //nolint:mnd // default batch size
		// access_id is write attribution (membership used at create); not a
		// read-isolation key and not used in Keto. Immutable like tenant/partition.
		immutableFields:           []string{"id", "created_at", "tenant_id", "partition_id", "access_id"},
		allowedFields:             make(map[string]struct{}),
		bulkCreateConflictColumns: cfg.bulkCreateConflictColumns,
	}

	// The table name and column whitelist come from the model. A pool whose connection
	// failed at startup has no database; parse with gorm's default naming then (what
	// gorm.Open uses), so building a repository never dereferences a missing connection
	// and the startup error is what the service reports.
	model := modelFactory()
	var (
		modelSchema *schema.Schema
		parseErr    error
	)
	if db := dbPool.DB(ctx, true); db != nil {
		if db.CreateBatchSize > 0 {
			repo.batchSize = db.CreateBatchSize
		}
		stmt := &gorm.Statement{DB: db}
		parseErr = stmt.Parse(model)
		modelSchema = stmt.Schema
	} else {
		modelSchema, parseErr = schema.Parse(model, &sync.Map{},
			schema.NamingStrategy{IdentifierMaxLength: gormIdentifierMaxLength})
	}
	if parseErr != nil || modelSchema == nil {
		// An unparsable model is a programming error: without a table name and columns
		// every query would be wrong, so fail at construction.
		panic(fmt.Errorf("datastore: cannot parse model %T: %w", model, parseErr))
	}

	repo.tableName = modelSchema.Table
	for _, field := range modelSchema.Fields {
		repo.ExtendFieldsAllowed(field.DBName)
	}
	// This column will be added via migration for search so we will always allow it
	repo.ExtendFieldsAllowed("searchable")

	return repo
}

func (br *baseRepository[T]) Pool() pool.Pool {
	return br.dbPool
}
func (br *baseRepository[T]) WorkManager() workerpool.Manager {
	return br.workMan
}

func (br *baseRepository[T]) FieldsImmutable() []string {
	return br.immutableFields
}

func (br *baseRepository[T]) FieldsAllowed() map[string]struct{} {
	return br.allowedFields
}
func (br *baseRepository[T]) ExtendFieldsAllowed(fields ...string) {
	for _, field := range fields {
		br.allowedFields[strings.ToLower(field)] = struct{}{}
	}
}

// IsFieldAllowed reports whether column is exactly an allowed column name: a plain
// identifier ("name") or a table-qualified one ("rosters.name") that is in the allow-list,
// or whose column part is (for joined searches). Anything else - operators, placeholders,
// spaces, quotes, comments - is rejected; filter keys such as "name = ?" are parsed by
// data.CompileFilter, which calls this only with the column it extracted.
func (br *baseRepository[T]) IsFieldAllowed(column string) error {
	column = strings.ToLower(strings.TrimSpace(column))
	if column == "" {
		return errors.New("column name cannot be empty")
	}
	if err := data.ValidateIdentifier(column); err != nil {
		return fmt.Errorf("invalid column name: %s", column)
	}
	if _, ok := br.allowedFields[column]; ok {
		return nil
	}
	if _, bare, qualified := strings.Cut(column, "."); qualified {
		if _, ok := br.allowedFields[bare]; ok {
			return nil
		}
	}
	return fmt.Errorf("invalid column name: %s", column)
}

// GetByID retrieves an entity by its ID.
func (br *baseRepository[T]) GetByID(ctx context.Context, id string) (T, error) {
	entity := br.modelFactory()
	// Use indexed lookup with prepared statement
	err := br.Pool().DB(ctx, true).Preload(clause.Associations).Where("id = ?", id).First(entity).Error
	if err != nil {
		var zero T
		return zero, err
	}
	return entity, err
}

// Create creates a new entity in the database.
// It is intended for new entities and will return an error if the entity's version is greater than 0.
func (br *baseRepository[T]) Create(ctx context.Context, entity T) error {
	// Prevent updating existing entities with Create.
	if entity.GetVersion() > 0 {
		return errors.New("entity version is more than 0, consider using Update instead of Create")
	}

	// Use GORM's Create for new entities, which is more direct than Save.
	// Create overrides the base repository's Create to use a plain insert.
	return br.Pool().DB(ctx, false).Create(entity).Error
}

func (br *baseRepository[T]) BatchSize() int {
	return br.batchSize
}

// BulkCreate inserts multiple entities efficiently in a single transaction.
// The conflict target defaults to bare ON CONFLICT DO NOTHING so the same
// repository works for plain-PK and composite-PK (hypertable) tables.
// Callers that need inference against a specific unique index set it via
// WithBulkCreateConflictColumns at construction.
func (br *baseRepository[T]) BulkCreate(ctx context.Context, entities []T) error {
	if len(entities) == 0 {
		return nil
	}

	onConflict := clause.OnConflict{DoNothing: true}
	if len(br.bulkCreateConflictColumns) > 0 {
		onConflict.Columns = br.bulkCreateConflictColumns
	}

	// CreateInBatches uses GORM's batch insert which is more efficient;
	// the batch size is configured in pool options (InsertBatchSize).
	return br.Pool().DB(ctx, false).Clauses(onConflict).
		CreateInBatches(entities, br.BatchSize()).Error
}

// validateAffectedColumns checks if all columns are valid and allowed.
func (br *baseRepository[T]) validateAffectedColumns(affectedColumns []string) error {
	for _, col := range affectedColumns {
		if err := br.IsFieldAllowed(col); err != nil {
			return err
		}
	}
	return nil
}

// Update updates an entity with optimistic locking.
// affectedFields specifies which columns to update. If empty, all non-zero fields are updated.
// Returns the number of rows affected.
func (br *baseRepository[T]) Update(ctx context.Context, entity T, affectedFields ...string) (int64, error) {
	// Validate entity has an ID
	if entity.GetID() == "" {
		return 0, errors.New("entity ID is required")
	}

	// Validate affected columns if provided
	if len(affectedFields) > 0 {
		if err := br.validateAffectedColumns(affectedFields); err != nil {
			return 0, err
		}
	}

	currentVersion := entity.GetVersion()

	// Build update query with optimistic locking (efficient single query)
	query := br.Pool().DB(ctx, false).
		Model(entity).
		Where("id = ? AND version = ?", entity.GetID(), currentVersion)

	// Apply column selection if specified
	if len(affectedFields) > 0 {
		query = query.Select(affectedFields)
	} else {
		// Only omit immutable fields when updating all fields
		query = query.Omit(br.FieldsImmutable()...)
	}

	// Execute update - single database round trip
	result := query.Updates(entity)

	return result.RowsAffected, result.Error
}

// BulkUpdate efficiently updates multiple entities by their IDs with the same values.
// This performs a single UPDATE query with WHERE id IN (...) for maximum efficiency.
// Returns the number of rows affected.
func (br *baseRepository[T]) BulkUpdate(ctx context.Context, entityIDs []string, params map[string]any) (int64, error) {
	if len(entityIDs) == 0 {
		return 0, nil
	}

	if len(params) == 0 {
		return 0, errors.New("no parameters provided for update")
	}

	// Validate all column names in params
	for col := range params {
		if err := br.IsFieldAllowed(col); err != nil {
			return 0, err
		}
		if slices.Contains(br.FieldsImmutable(), col) {
			return 0, fmt.Errorf("cannot bulk update immutable field: %s", col)
		}
	}

	// Execute efficient bulk update - single query for all IDs
	// Use Table() instead of Model() to avoid GORM issues with empty entities
	result := br.Pool().DB(ctx, false).
		Table(br.tableName).
		Where("id IN ?", entityIDs).
		Updates(params)

	return result.RowsAffected, result.Error
}

// Delete soft deletes an entity by its ID without fetching it first.
func (br *baseRepository[T]) Delete(ctx context.Context, id string) error {
	entity := br.modelFactory()
	result := br.Pool().DB(ctx, false).Where("id = ?", id).Delete(entity)

	if result.Error != nil {
		return result.Error
	}

	// Check if any rows were affected (object existed and was deleted)
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}

	return nil
}

// DeleteBatch soft deletes multiple entities by their IDs in a single query.
func (br *baseRepository[T]) DeleteBatch(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	entity := br.modelFactory()
	return br.Pool().DB(ctx, false).Where("id IN ?", ids).Delete(entity).Error
}

// Count returns the total number of entities.
func (br *baseRepository[T]) Count(ctx context.Context) (int64, error) {
	var count int64
	// Use table name directly instead of creating model instance
	err := br.Pool().DB(ctx, true).Table(br.tableName).Count(&count).Error
	return count, err
}

// CountBy returns the count of entities matching the given properties.
func (br *baseRepository[T]) CountBy(ctx context.Context, properties map[string]any) (int64, error) {
	var count int64
	query := br.Pool().DB(ctx, true).Table(br.tableName)

	// Apply filters with validation
	for key, value := range properties {
		if err := br.IsFieldAllowed(key); err != nil {
			return 0, err
		}
		query = query.Where(key+" = ?", value)
	}

	err := query.Count(&count).Error
	return count, err
}

// GetLastestBy retrieves the most recent entity matching the given properties.
func (br *baseRepository[T]) GetLastestBy(ctx context.Context, properties map[string]any) (T, error) {
	entity := br.modelFactory()
	query := br.Pool().DB(ctx, true)

	// Apply filters with validation
	for key, value := range properties {
		if err := br.IsFieldAllowed(key); err != nil {
			return entity, err
		}
		query = query.Where(key+" = ?", value)
	}

	// Order by created_at DESC for "latest"
	err := query.Order("created_at DESC").First(entity).Error
	return entity, err
}

// GetAllBy retrieves entities matching the given properties with pagination.
func (br *baseRepository[T]) GetAllBy(ctx context.Context, properties map[string]any, offset, limit int) ([]T, error) {
	var entities []T

	query := br.Pool().DB(ctx, true).Offset(offset)

	if limit > 0 {
		query = query.Limit(limit)
	}

	// Apply filters with validation
	for key, value := range properties {
		if err := br.IsFieldAllowed(key); err != nil {
			return nil, err
		}
		query = query.Where(key+" = ?", value)
	}

	// Fixed: Pass pointer to slice
	err := query.Find(&entities).Error
	return entities, err
}

// Search performs a complex search with pagination and filtering.
func (br *baseRepository[T]) Search(
	ctx context.Context,
	query *data.SearchQuery,
) (workerpool.JobResultPipe[[]T], error) {
	return data.StableSearch[T](
		ctx, br.workMan, query, func(ctx context.Context, query *data.SearchQuery) ([]T, error) {
			return data.SearchFunc[T](ctx, br.Pool().DB(ctx, true), query, br.IsFieldAllowed)
		},
	)
}
