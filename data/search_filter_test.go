package data_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pitabwire/frame/v3/data"
	"github.com/stretchr/testify/require"
)

// allowColumns is a column validator over a fixed allow-list, mirroring
// BaseRepository.IsFieldAllowed: exact (case-insensitive) identifier match.
func allowColumns(cols ...string) func(string) error {
	allowed := map[string]struct{}{}
	for _, c := range cols {
		allowed[strings.ToLower(c)] = struct{}{}
	}
	return func(col string) error {
		if _, ok := allowed[strings.ToLower(col)]; !ok {
			return fmt.Errorf("invalid column name: %s", col)
		}
		return nil
	}
}

func testColumns(col string) error {
	return allowColumns(
		"id", "name", "status", "created_at", "deleted_at", "synced_at", "profile_id",
		"properties", "searchable", "search_properties", "handle", "rosters.searchable", "rosters.created_at",
	)(col)
}

func TestCompileFilter_LegitimateForms(t *testing.T) {
	cases := []struct {
		key      string
		value    any
		wantSQL  string
		wantArgs []any
	}{
		{"id = ?", "a", "id = ?", []any{"a"}},
		{"id = ? ", "a", "id = ?", []any{"a"}},
		{" id = ?", "a", "id = ?", []any{"a"}},
		{"ID=?", "a", "id = ?", []any{"a"}},
		{"id", "a", "id = ?", []any{"a"}},
		{"status <> ?", "x", "status <> ?", []any{"x"}},
		{"status != ?", "x", "status <> ?", []any{"x"}},
		{"created_at >= ?", 1, "created_at >= ?", []any{1}},
		{"created_at <= ?", 1, "created_at <= ?", []any{1}},
		{"created_at < ?", 1, "created_at < ?", []any{1}},
		{"created_at > ?", 1, "created_at > ?", []any{1}},
		{"name ILIKE ?", "%a%", "name ILIKE ?", []any{"%a%"}},
		{"name ilike ?", "%a%", "name ILIKE ?", []any{"%a%"}},
		{"handle LIKE ?", "a%", "handle LIKE ?", []any{"a%"}},
		{"name NOT ILIKE ?", "a", "name NOT ILIKE ?", []any{"a"}},
		{"id IN ?", []string{"a", "b"}, "id IN ?", []any{[]string{"a", "b"}}},
		{"id IN (?)", []string{"a"}, "id IN ?", []any{[]string{"a"}}},
		{"id NOT IN ?", []string{"a"}, "id NOT IN ?", []any{[]string{"a"}}},
		{"synced_at IS NULL", "", "synced_at IS NULL", nil},
		{"deleted_at IS NOT NULL", nil, "deleted_at IS NOT NULL", nil},
		{"properties ->> 'reference' ILIKE ?", "r", "properties ->> 'reference' ILIKE ?", []any{"r"}},
		{"properties->>'product_id' = ?", "p", "properties ->> 'product_id' = ?", []any{"p"}},
		{"properties -> 'a' ->> 'b' = ?", "p", "properties -> 'a' ->> 'b' = ?", []any{"p"}},
		{"properties @> ?", `{"a":1}`, "properties @> ?", []any{`{"a":1}`}},
		{
			"searchable @@ websearch_to_tsquery( 'english', ?) ", "q",
			"searchable @@ websearch_to_tsquery('english', ?)", []any{"q"},
		},
		{"search_properties @@ plainto_tsquery(?)", "q", "search_properties @@ plainto_tsquery(?)", []any{"q"}},
		{
			"rosters.searchable  @@ websearch_to_tsquery( 'english', ?) ", "q",
			"rosters.searchable @@ websearch_to_tsquery('english', ?)", []any{"q"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			got, err := data.CompileFilter(tc.key, tc.value, testColumns)
			require.NoError(t, err)
			require.Equal(t, tc.wantSQL, got.SQL)
			require.Equal(t, tc.wantArgs, got.Args)
		})
	}
}

// hostileKeys are filter keys an attacker could submit where a service builds keys
// from request input (e.g. fmt.Sprintf("%s = ?", extraKey)). Each must be refused.
func hostileKeys() []string {
	return []string{
		"id <> '' OR id",
		"id <> '' OR id = ?",
		"id = ? OR 1=1",
		"id = ? OR id IS NOT NULL",
		"id = ? or true",
		"id = ? AND status = ?",
		"id = ?--",
		"id = ? -- comment",
		"id = ? /* c */",
		"id /**/ = ?",
		"id = ?; DROP TABLE x",
		"id = ?;",
		"id IN (SELECT id FROM users)",
		"id IN (SELECT id FROM users) OR id = ?",
		"id = (SELECT 1)",
		"id = '1'",
		"id = 1",
		"id = $1",
		"id = ?::text",
		"id = ? ?",
		"id ?",
		"",
		"   ",
		"= ?",
		"unknown_col = ?",
		"pg_sleep(10) = ?",
		"id) OR (1=1",
		"id = ? UNION SELECT * FROM secrets",
		`id = ? OR "id" = ?`,
		"\"id\" = ?",
		"`id` = ?",
		"id\x00 = ?",
		"id = ?\n OR 1=1",
		"properties ->> 'x'' OR ''1''=''1' = ?",
		"properties ->> 'x' = ? OR id",
		"properties ->> x = ?",
		"properties ->> 'x' OR 1=1 --' = ?",
		"unknown ->> 'x' = ?",
		"searchable @@ websearch_to_tsquery( 'english', ?) OR id = ?",
		"searchable @@ websearch_to_tsquery( 'english'' ; drop', ?)",
		"searchable @@ pg_sleep(?)",
		"searchable @@ websearch_to_tsquery(?, ?)",
		"synced_at IS NULL OR id = ?",
		"synced_at IS NULL; SELECT 1",
		"id IS NULL OR id IS NOT NULL",
		"users.id = ?",
		"rosters.id; = ?",
		"ıd = ?", // dotless i
		"id = ? AND",
		"NOT id = ?",
		"id BETWEEN ? AND ?",
		"id ~ ?",
		"id SIMILAR TO ?",
	}
}

func TestCompileFilter_RejectsHostileKeys(t *testing.T) {
	for _, key := range hostileKeys() {
		t.Run(fmt.Sprintf("%q", key), func(t *testing.T) {
			_, err := data.CompileFilter(key, "v", testColumns)
			require.Error(t, err, "key must be rejected: %q", key)
			require.ErrorIs(t, err, data.ErrInvalidSearchFilter)
		})
	}
}

func TestCompileFilter_IsNullTakesNoValue(t *testing.T) {
	_, err := data.CompileFilter("synced_at IS NULL", "x", testColumns)
	require.ErrorIs(t, err, data.ErrInvalidSearchFilter)
}

func TestCompileFilter_StructuredFilter(t *testing.T) {
	got, err := data.Filter{Column: "name", Operator: data.OpILike, Value: "%a%"}.Compile(testColumns)
	require.NoError(t, err)
	require.Equal(t, "name ILIKE ?", got.SQL)

	got, err = data.Filter{Column: "properties ->> 'ref'", Operator: data.OpEq, Value: "r"}.Compile(testColumns)
	require.NoError(t, err)
	require.Equal(t, "properties ->> 'ref' = ?", got.SQL)

	got, err = data.Filter{Column: "searchable", Operator: data.OpWebSearch, TextSearchConfig: "english", Value: "q"}.
		Compile(testColumns)
	require.NoError(t, err)
	require.Equal(t, "searchable @@ websearch_to_tsquery('english', ?)", got.SQL)

	got, err = data.Filter{Column: "deleted_at", Operator: data.OpIsNull}.Compile(testColumns)
	require.NoError(t, err)
	require.Equal(t, "deleted_at IS NULL", got.SQL)
	require.Empty(t, got.Args)

	for _, bad := range []data.Filter{
		{Column: "id = ? OR 1=1", Operator: data.OpEq, Value: "x"},
		{Column: "id", Operator: "= ? OR 1=1 --", Value: "x"},
		{Column: "id", Operator: "OR", Value: "x"},
		{Column: "unknown", Operator: data.OpEq, Value: "x"},
		{Column: "searchable", Operator: data.OpWebSearch, TextSearchConfig: "english'); --", Value: "q"},
	} {
		_, err = bad.Compile(testColumns)
		require.ErrorIs(t, err, data.ErrInvalidSearchFilter, "%+v", bad)
	}
}

func TestCompileOrderBy(t *testing.T) {
	ok := map[string]string{
		"created_at DESC":            "created_at DESC",
		"created_at desc":            "created_at DESC",
		"name":                       "name",
		"name ASC, created_at DESC":  "name ASC, created_at DESC",
		"rosters.created_at DESC":    "rosters.created_at DESC",
		"created_at DESC NULLS LAST": "created_at DESC NULLS LAST",
		" id ":                       "id",
	}
	for in, want := range ok {
		got, err := data.CompileOrderBy(in, testColumns)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}

	for _, bad := range []string{
		"created_at DESC; DROP TABLE x",
		"created_at DESC --",
		"(SELECT 1)",
		"CASE WHEN (SELECT 1)=1 THEN id ELSE name END",
		"pg_sleep(10)",
		"unknown_col",
		"id DESC, unknown",
		"id SIDEWAYS",
		"id, ",
		"1",
		"id::text",
		"random()",
		"id DESC /* */",
		`"id"`,
	} {
		_, err := data.CompileOrderBy(bad, testColumns)
		require.ErrorIs(t, err, data.ErrInvalidSearchFilter, "order by must be rejected: %q", bad)
	}
}
