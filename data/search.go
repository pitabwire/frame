package data

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pitabwire/util"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/pitabwire/frame/v3/workerpool"
)

// defaultBatchSize limits pagination batches to keep memory usage predictable.
const defaultBatchSize = 50

// SearchQuery captures the minimal information a repository needs to translate
// a high-level search request into storage-specific operations. The query is
// constructed via functional options and is treated as immutable after
// creation so that the worker-pool driven search pipeline can safely share it
// between goroutines.
//
// Fields:
//   - `Query` holds the raw text or identifier provided by the caller. Repository
//     implementations are free to interpret it (for example, applying full-text
//     search) but should avoid mutating it.
//   - `FiltersOrByQuery` stores OR filters whose values indicate how the `Query`
//     should be interpolated into storage-level predicates (e.g. `LIKE ?`).
//   - `FiltersAndByValue` stores exact-match filters that are combined using AND
//     semantics.
//   - `TimePeriod` optionally restricts results to a date range on a specific
//     column.
//   - `Pagination` tracks the intended result window and streaming batch size.
type SearchQuery struct {

	// Keys are single predicates validated by CompileFilter ("column = ?", "column ILIKE ?",
	// "properties ->> 'key' = ?", "column IS NULL", ...); a bare column means "column = ?".
	// Values are always bound as parameters. Keys are never passed to SQL verbatim.
	FiltersOrByValue  map[string]any
	FiltersAndByValue map[string]any

	// Filters and OrFilters are structured predicates (preferred over string keys).
	Filters   []Filter
	OrFilters []Filter

	// Clauses are trusted, code-built predicates (e.g. gorm.Expr("a IS NULL OR a = ?", v)),
	// AND-ed into the query as-is. Never build them from request input.
	Clauses []clause.Expression

	TimePeriod *TimePeriod
	Pagination *Paginator

	// OrderBy is validated by CompileOrderBy: "column [ASC|DESC] [NULLS FIRST|LAST], ...".
	OrderBy string
}

// SearchOption mutates a `SearchQuery` during construction. Options are
// provided to `NewSearchQuery()` to override pagination defaults, attach
// filters, or scope execution to a time period.
type SearchOption func(*SearchQuery)

// NewSearchQuery builds a `SearchQuery` with sensible pagination defaults and
// applies the provided options. The paginator stores offsets in terms of page
// numbers; once options are applied we convert the supplied offset into the
// absolute row offset expected by downstream code.
func NewSearchQuery(opts ...SearchOption) *SearchQuery {
	sq := SearchQuery{
		Pagination: &Paginator{
			Offset:    0,
			Limit:     defaultBatchSize,
			BatchSize: defaultBatchSize,
		},
	}

	for _, opt := range opts {
		opt(&sq)
	}

	if sq.Pagination.Limit <= 0 {
		sq.Pagination.Limit = defaultBatchSize
	}

	if sq.Pagination.Limit <= defaultBatchSize {
		sq.Pagination.BatchSize = sq.Pagination.Limit
	}

	if sq.Pagination.BatchSize > defaultBatchSize {
		sq.Pagination.BatchSize = defaultBatchSize
	}

	sq.Pagination.Offset *= sq.Pagination.Limit

	return &sq
}

// Paginator tracks the current pagination state for a query. It keeps the
// desired `Limit` alongside the currently loaded `Offset` and the `BatchSize`
// used when streaming batched results through the worker pool.
type Paginator struct {
	Offset int
	Limit  int

	BatchSize int
}

// TimePeriod is an inclusive date range constraint that can be applied to a search
// query. The repository-layer decides which column is filtered via `Field`.
type TimePeriod struct {
	Field     string
	StartDate *time.Time
	StopDate  *time.Time
}

// CanLoad reports whether the paginator is still within the requested limit.
func (p *Paginator) CanLoad() bool {
	return p.Offset < p.Limit
}

// SetBatchSize overrides the streaming batch size. It is primarily used by
// tests to exercise edge cases.
func (p *Paginator) SetBatchSize(batchSize int) {
	p.BatchSize = batchSize
}

// Stop updates the offset after a batch is processed and indicates whether the
// search should stop because fewer rows than requested were returned.
func (p *Paginator) Stop(loadedCount int) bool {
	p.Offset += loadedCount
	if p.Offset+p.BatchSize > p.Limit {
		p.BatchSize = p.Limit - p.Offset
	}

	return loadedCount < p.BatchSize
}

// StableSearch executes the provided `searchFunc` until the paginator reports
// that all results have been consumed, streaming batches through the
// workerpool. It is safe to call from multiple goroutines; the provided
// `workerpool.Manager` coordinates execution and buffering of results.
func StableSearch[T any](
	ctx context.Context, workMan workerpool.Manager,
	query *SearchQuery, searchFunc func(ctx context.Context, query *SearchQuery) ([]T, error),
) (workerpool.JobResultPipe[[]T], error) {
	job := workerpool.NewJob(func(ctx context.Context, jobResult workerpool.JobResultPipe[[]T]) error {
		paginator := query.Pagination
		for paginator.CanLoad() {
			resultList, err := searchFunc(ctx, query)
			if err != nil {
				return jobResult.WriteError(ctx, err)
			}

			err = jobResult.WriteResult(ctx, resultList)
			if err != nil {
				return err
			}

			if paginator.Stop(len(resultList)) {
				break
			}
		}
		return nil
	})

	err := workerpool.SubmitJob(ctx, workMan, job)
	if err != nil {
		return nil, err
	}

	return job, nil
}

// WithSearchOffset configures the paginator to start from the provided page
// number. The actual row offset is derived inside `NewSearchQuery()`.
func WithSearchOffset(offset int) SearchOption {
	return func(query *SearchQuery) {
		query.Pagination.Offset = offset
	}
}

// WithSearchLimit sets the total number of rows the paginator should attempt to
// load before terminating.
func WithSearchLimit(limit int) SearchOption {
	return func(query *SearchQuery) {
		query.Pagination.Limit = limit
	}
}

// WithSearchBatchSize allows callers to request a specific streaming batch
// size. Values larger than `defaultBatchSize` are capped when the query is
// constructed.
func WithSearchBatchSize(batchSize int) SearchOption {
	return func(query *SearchQuery) {
		query.Pagination.BatchSize = batchSize
	}
}

// WithSearchFiltersOrByValue supplies OR filters whose values are map entries
// the keys should have query selection, e.g. `LIKE ?`.
func WithSearchFiltersOrByValue(filters map[string]any) SearchOption {
	return func(query *SearchQuery) {
		query.FiltersOrByValue = filters
	}
}

// WithSearchFiltersAndByValue supplies AND filters whose values are compared
// for equality in repository implementations. The keys should have query selection e.g. `id LIKE ?`.
func WithSearchFiltersAndByValue(filters map[string]any) SearchOption {
	return func(query *SearchQuery) {
		query.FiltersAndByValue = filters
	}
}

// WithSearchFilters adds structured predicates combined with AND.
func WithSearchFilters(filters ...Filter) SearchOption {
	return func(query *SearchQuery) {
		query.Filters = append(query.Filters, filters...)
	}
}

// WithSearchOrFilters adds structured predicates combined with OR (as one group).
func WithSearchOrFilters(filters ...Filter) SearchOption {
	return func(query *SearchQuery) {
		query.OrFilters = append(query.OrFilters, filters...)
	}
}

// WithSearchClauses adds trusted, code-built predicates combined with AND. They are not
// validated: use them only for constant SQL written in code, never for request input.
func WithSearchClauses(clauses ...clause.Expression) SearchOption {
	return func(query *SearchQuery) {
		query.Clauses = append(query.Clauses, clauses...)
	}
}

// WithSearchOrderBy sets the ORDER BY list (validated when the search runs).
func WithSearchOrderBy(orderBy string) SearchOption {
	return func(query *SearchQuery) {
		query.OrderBy = orderBy
	}
}

// WithSearchByTimePeriod constrains the search to the provided date range.
func WithSearchByTimePeriod(period *TimePeriod) SearchOption {
	return func(query *SearchQuery) {
		query.TimePeriod = period
	}
}

// SearchFunc performs a complex search with pagination and filtering.
// It accepts a validation function to check column names, allowing flexible validation strategies.
func SearchFunc[T any](
	ctx context.Context,
	dbConnection *gorm.DB,
	query *SearchQuery,
	validateColumn func(string) error,
) ([]T, error) {
	var entities []T

	util.Log(ctx).Debug("initiating a search query")

	paginator := query.Pagination

	limit := paginator.BatchSize
	if limit <= 0 {
		limit = paginator.Limit
	}
	if limit <= 0 {
		limit = 50
	}

	db := dbConnection.
		Limit(limit).
		Offset(paginator.Offset)

	db, err := applySearchQuery(db, query, validateColumn)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("rejected search query")
		return nil, err
	}

	// Execute query with pointer to slice
	err = db.Find(&entities).Error

	return entities, err
}

// applySearchQuery validates every caller-supplied fragment of query (order by, time
// period column, filter keys, structured filters) and applies it to db. Nothing from the
// query reaches SQL except canonical predicates rebuilt by the validators and bound values.
//
//nolint:gocognit // one validated branch per query component
func applySearchQuery(db *gorm.DB, query *SearchQuery, validateColumn func(string) error) (*gorm.DB, error) {
	if query.OrderBy != "" {
		orderBy, err := CompileOrderBy(query.OrderBy, validateColumn)
		if err != nil {
			return nil, err
		}
		db = db.Order(orderBy)
	}

	if query.TimePeriod != nil {
		field := strings.TrimSpace(query.TimePeriod.Field)
		if err := ValidateIdentifier(field); err != nil {
			return nil, err
		}
		if err := validateColumn(field); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidSearchFilter, err)
		}
		db = db.Where(
			field+" BETWEEN ? AND ?",
			query.TimePeriod.StartDate.Format(time.RFC3339),
			query.TimePeriod.StopDate.Format(time.RFC3339))
	}

	for _, key := range sortedKeys(query.FiltersAndByValue) {
		c, err := CompileFilter(key, query.FiltersAndByValue[key], validateColumn)
		if err != nil {
			return nil, err
		}
		db = db.Where(c.SQL, c.Args...)
	}
	for _, f := range query.Filters {
		c, err := f.Compile(validateColumn)
		if err != nil {
			return nil, err
		}
		db = db.Where(c.SQL, c.Args...)
	}
	for _, expr := range query.Clauses {
		db = db.Where(expr)
	}

	var orClauses []string
	var orValues []any
	for _, key := range sortedKeys(query.FiltersOrByValue) {
		c, err := CompileFilter(key, query.FiltersOrByValue[key], validateColumn)
		if err != nil {
			return nil, err
		}
		orClauses = append(orClauses, c.SQL)
		orValues = append(orValues, c.Args...)
	}
	for _, f := range query.OrFilters {
		c, err := f.Compile(validateColumn)
		if err != nil {
			return nil, err
		}
		orClauses = append(orClauses, c.SQL)
		orValues = append(orValues, c.Args...)
	}
	if len(orClauses) > 0 {
		// Example: (name ILIKE ? OR topic ILIKE ?)
		db = db.Where("("+strings.Join(orClauses, " OR ")+")", orValues...)
	}
	return db, nil
}

// sortedKeys gives a deterministic predicate order (stable SQL, plan cache friendly).
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
