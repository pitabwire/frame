package datastore_test

import (
	"context"
	"testing"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// SearchEntity carries a jsonb column so jsonb-path filters are exercised.
type SearchEntity struct {
	data.BaseModel
	Name       string       `gorm:"type:varchar(255)"`
	Status     string       `gorm:"type:varchar(50)"`
	Properties data.JSONMap `gorm:"type:jsonb"`
}

func drainSearch[T any](
	ctx context.Context, t *testing.T, repo datastore.BaseRepository[T], q *data.SearchQuery,
) ([]T, error) {
	t.Helper()
	pipe, err := repo.Search(ctx, q)
	if err != nil {
		return nil, err
	}
	var out []T
	for {
		res, ok := pipe.ReadResult(ctx)
		if !ok {
			return out, nil
		}
		if res.IsError() {
			return out, res.Error()
		}
		out = append(out, res.Item()...)
	}
}

func (s *RepositoryTestSuite) setupSearchRepo(
	ctx context.Context, t *testing.T, dep *definition.DependencyOption,
) (context.Context, datastore.BaseRepository[*SearchEntity], func()) {
	t.Helper()
	db := dep.ByIsDatabase(ctx)
	ctx, svc := frame.NewService(
		frame.WithName("Search Injection Service"),
		frame.WithDatastore(pool.WithConnection(db.GetDS(ctx).String(), false)),
	)
	svc.Init(ctx)

	dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
	gdb := dbPool.DB(ctx, false)
	require.NoError(t, gdb.Migrator().DropTable(&SearchEntity{}))
	require.NoError(t, gdb.AutoMigrate(&SearchEntity{}))

	repo := datastore.NewBaseRepository[*SearchEntity](
		ctx, dbPool, svc.WorkManager(), func() *SearchEntity { return &SearchEntity{} },
	)
	for _, e := range []*SearchEntity{
		{Name: "alpha", Status: "active", Properties: data.JSONMap{"ref": "r-1"}},
		{Name: "beta", Status: "inactive", Properties: data.JSONMap{"ref": "r-2"}},
		{Name: "gamma", Status: "active", Properties: data.JSONMap{"ref": "r-3"}},
	} {
		require.NoError(t, repo.Create(ctx, e))
	}
	return ctx, repo, func() { svc.Stop(ctx) }
}

// TestSearchRejectsInjectedFilterKeys proves the reported injection (a key such as
// "id <> ” OR id" built from request extras) no longer widens the result set.
func (s *RepositoryTestSuite) TestSearchRejectsInjectedFilterKeys() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx, repo, stop := s.setupSearchRepo(t.Context(), t, dep)
		defer stop()

		hostile := []string{
			"id <> '' OR id",
			"id <> '' OR id = ?",
			"name = ? OR 1=1",
			"name = ? OR name IS NOT NULL",
			"name = ? --",
			"name = ?; DELETE FROM search_entities",
			"id IN (SELECT id FROM search_entities)",
			"properties ->> 'ref' = ? OR id",
		}
		for _, key := range hostile {
			for name, q := range map[string]*data.SearchQuery{
				"and": data.NewSearchQuery(data.WithSearchFiltersAndByValue(map[string]any{key: "nobody"})),
				"or":  data.NewSearchQuery(data.WithSearchFiltersOrByValue(map[string]any{key: "nobody"})),
			} {
				rows, err := drainSearch(ctx, t, repo, q)
				require.ErrorIs(t, err, data.ErrInvalidSearchFilter, "%s key %q", name, key)
				require.Empty(t, rows, "%s key %q returned rows", name, key)
			}
		}

		for _, ob := range []string{
			"name; DELETE FROM search_entities",
			"(SELECT 1)",
			"CASE WHEN (SELECT count(*) FROM search_entities) > 0 THEN name ELSE id END",
		} {
			q := data.NewSearchQuery()
			q.OrderBy = ob
			rows, err := drainSearch(ctx, t, repo, q)
			require.ErrorIs(t, err, data.ErrInvalidSearchFilter, "order by %q", ob)
			require.Empty(t, rows)
		}

		count, err := repo.Count(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(3), count, "no hostile statement may have modified data")
	})
}

// TestSearchLegitimateFilterForms keeps every key form used by downstream services working.
func (s *RepositoryTestSuite) TestSearchLegitimateFilterForms() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx, repo, stop := s.setupSearchRepo(t.Context(), t, dep)
		defer stop()

		cases := []struct {
			name  string
			opts  []data.SearchOption
			order string
			want  []string
		}{
			{
				"eq",
				[]data.SearchOption{data.WithSearchFiltersAndByValue(map[string]any{"status = ?": "active"})},
				"name ASC",
				[]string{"alpha", "gamma"},
			},
			{
				"bare column",
				[]data.SearchOption{data.WithSearchFiltersAndByValue(map[string]any{"status": "inactive"})},
				"",
				[]string{"beta"},
			},
			{
				"ilike or",
				[]data.SearchOption{
					data.WithSearchFiltersOrByValue(map[string]any{"name ILIKE ?": "%amm%", "status = ?": "inactive"}),
				},
				"name DESC",
				[]string{"gamma", "beta"},
			},
			{
				"in",
				[]data.SearchOption{
					data.WithSearchFiltersAndByValue(map[string]any{"name IN ?": []string{"alpha", "beta"}}),
				},
				"name",
				[]string{"alpha", "beta"},
			},
			{
				"is null",
				[]data.SearchOption{data.WithSearchFiltersAndByValue(map[string]any{"deleted_at IS NULL": ""})},
				"name",
				[]string{"alpha", "beta", "gamma"},
			},
			{
				"jsonb path",
				[]data.SearchOption{
					data.WithSearchFiltersAndByValue(map[string]any{"properties ->> 'ref' ILIKE ?": "r-2"}),
				},
				"",
				[]string{"beta"},
			},
			{"structured", []data.SearchOption{data.WithSearchFilters(
				data.Filter{Column: "status", Operator: data.OpEq, Value: "active"},
				data.Filter{Column: "properties ->> 'ref'", Operator: data.OpNotILike, Value: "r-1"},
			)}, "", []string{"gamma"}},
			{"structured or", []data.SearchOption{data.WithSearchOrFilters(
				data.Filter{Column: "name", Operator: data.OpEq, Value: "alpha"},
				data.Filter{Column: "name", Operator: data.OpEq, Value: "beta"},
			)}, "name", []string{"alpha", "beta"}},
			{"trusted clause", []data.SearchOption{data.WithSearchClauses(
				gorm.Expr("status IS NULL OR status = ?", "inactive"),
			)}, "", []string{"beta"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				q := data.NewSearchQuery(tc.opts...)
				q.OrderBy = tc.order
				rows, err := drainSearch(ctx, t, repo, q)
				require.NoError(t, err)
				var names []string
				for _, r := range rows {
					names = append(names, r.Name)
				}
				if tc.order == "" {
					require.ElementsMatch(t, tc.want, names)
				} else {
					require.Equal(t, tc.want, names)
				}
			})
		}
	})
}

// TestFieldAllowedIsExact closes the first-word-only check used by CountBy/GetAllBy/GetLastestBy
// and BulkUpdate, which append " = ?" to the key.
func (s *RepositoryTestSuite) TestFieldAllowedIsExact() {
	s.WithTestDependancies(s.T(), func(t *testing.T, dep *definition.DependencyOption) {
		ctx, repo, stop := s.setupSearchRepo(t.Context(), t, dep)
		defer stop()

		require.NoError(t, repo.IsFieldAllowed("name"))
		require.NoError(t, repo.IsFieldAllowed(" NAME "))
		for _, bad := range []string{"name asc", "id <> '' OR id", "name = ? OR 1=1 --", "name;", "search_entities.name x"} {
			require.Error(t, repo.IsFieldAllowed(bad), bad)
		}

		n, err := repo.CountBy(ctx, map[string]any{"id <> '' OR id": "x"})
		require.Error(t, err)
		require.Zero(t, n)

		rows, err := repo.GetAllBy(ctx, map[string]any{"id <> '' OR id": "x"}, 0, 10)
		require.Error(t, err)
		require.Empty(t, rows)

		affected, err := repo.BulkUpdate(ctx, []string{"x"}, map[string]any{"status = 'pwned', name": "y"})
		require.Error(t, err)
		require.Zero(t, affected)

		n, err = repo.CountBy(ctx, map[string]any{"status": "active"})
		require.NoError(t, err)
		require.Equal(t, int64(2), n)
	})
}
