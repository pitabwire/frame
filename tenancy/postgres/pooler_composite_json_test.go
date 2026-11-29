package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// Composite Go values (structs, maps, slices without a pgx array type, and
// pointers to them) have no encoding pgx can choose without the parameter's
// type. They bind by the described parameter OID, so pgx's JSON codec
// marshals them for json/jsonb and its array codec encodes them for arrays.

type compAddr struct {
	Street string `json:"street"`
	Zip    int    `json:"zip"`
}

type compProfile struct {
	Name  string         `json:"name"`
	Addr  compAddr       `json:"addr"`
	Ptr   *compAddr      `json:"ptr"`
	Tags  []string       `json:"tags"`
	Items []compAddr     `json:"items"`
	Meta  map[string]any `json:"meta"`
}

// compTags is a named string slice: pgx has no OID-less plan for it.
type compTags []string

const compositeColumns = `doc jsonb, doc_json json, tags text[], nums int8[], blob bytea, note text`

func compositeProfile() compProfile {
	return compProfile{
		Name:  "p",
		Addr:  compAddr{Street: "main", Zip: 1},
		Ptr:   &compAddr{Street: "ptr", Zip: 2},
		Tags:  []string{"a", "b"},
		Items: []compAddr{{Street: "i1"}, {Street: "i2", Zip: 3}},
		Meta:  map[string]any{"k": []any{1.0, "x"}, "deep": map[string]any{"z": true}},
	}
}

const compositeProfileJSON = `{"name":"p","addr":{"street":"main","zip":1},"ptr":{"street":"ptr","zip":2},
	"tags":["a","b"],"items":[{"street":"i1","zip":0},{"street":"i2","zip":3}],
	"meta":{"k":[1,"x"],"deep":{"z":true}}}`

func (s *PoolerSuite) ensureCompositeTables() {
	ctx := s.T().Context()
	admin := s.open(s.admin, nil, dialect.ConnectionOptions{MaxOpen: 2}, false)
	s.Require().NoError(admin.Exec(`CREATE TABLE IF NOT EXISTS composite_docs (
		id bigserial PRIMARY KEY, tenant_id text, partition_id text, name text UNIQUE, ` +
		compositeColumns + `)`).Error)
	s.Require().NoError(tenpg.New().Install(ctx, admin, []tenancy.ModelInfo{
		{Table: "composite_docs", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}))
	s.Require().NoError(admin.Exec(`CREATE TABLE IF NOT EXISTS composite_plain (
		id bigserial PRIMARY KEY, tenant_id text, partition_id text, name text UNIQUE, ` +
		compositeColumns + `)`).Error)
	for _, t := range []string{"composite_docs", "composite_plain"} {
		s.Require().NoError(admin.Exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + t + ` TO ` + poolerAppUser).Error)
	}
	s.Require().NoError(admin.Exec(`GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO ` + poolerAppUser).Error)
}

// compEnv is one connection under test, scoped to one tenant and one row.
type compEnv struct {
	s      *PoolerSuite
	ctx    context.Context
	gdb    *gorm.DB
	sqlDB  *sql.DB
	table  string
	tenant string
	row    string
}

func compBlob() []byte { return []byte{0x00, '\\', 'x', '\'', 0xff} }

// create inserts the row through gorm from a map with the given columns.
func (e compEnv) create(cols map[string]any) {
	cols["tenant_id"], cols["partition_id"], cols["name"] = e.tenant, "p", e.row
	e.s.Require().NoError(e.gdb.Table(e.table).Create(cols).Error)
}

// exec runs a statement through database/sql.
func (e compEnv) exec(query string, args ...any) {
	_, err := e.sqlDB.ExecContext(e.ctx, query, args...)
	e.s.Require().NoError(err)
}

// insertSQL inserts the row through database/sql with one column set.
func (e compEnv) insertSQL(column string, value any) {
	e.exec(`INSERT INTO `+e.table+` (tenant_id, partition_id, name, `+column+`) VALUES ($1, 'p', $2, $3)`,
		e.tenant, e.row, value)
}

// text returns expr of the row as text ("" for NULL).
func (e compEnv) text(expr string) string {
	var v sql.NullString
	e.s.Require().NoError(e.gdb.Raw(`SELECT (`+expr+`)::text FROM `+e.table+` WHERE name = ?`, e.row).
		Row().Scan(&v))
	return v.String
}

func (e compEnv) byRow() *gorm.DB { return e.gdb.Table(e.table).Where("name = ?", e.row) }

// compositeCases are the composite bindings under test. gorm expands slice
// arguments into row constructors itself, so slices go through database/sql.
func compositeCases() []struct {
	name string
	run  func(compEnv)
} {
	return []struct {
		name string
		run  func(compEnv)
	}{
		{"struct into jsonb", func(e compEnv) {
			e.create(map[string]any{"doc": compAddr{Street: "s", Zip: 1}})
			e.s.JSONEq(`{"street":"s","zip":1}`, e.text("doc"))
		}},
		{"nested struct into jsonb and json", func(e compEnv) {
			e.create(map[string]any{"doc": compositeProfile(), "doc_json": compositeProfile()})
			e.s.JSONEq(compositeProfileJSON, e.text("doc"))
			e.s.JSONEq(compositeProfileJSON, e.text("doc_json"))
		}},
		{"pointer to struct into jsonb", func(e compEnv) {
			p := compositeProfile()
			e.create(map[string]any{"doc": &p})
			e.s.JSONEq(compositeProfileJSON, e.text("doc"))
		}},
		{"map into jsonb and json", func(e compEnv) {
			e.create(map[string]any{
				"doc":      map[string]any{"m": 1.0, "n": map[string]any{"x": []any{"y"}}},
				"doc_json": map[string]string{"s": "v"},
			})
			e.s.JSONEq(`{"m":1,"n":{"x":["y"]}}`, e.text("doc"))
			e.s.JSONEq(`{"s":"v"}`, e.text("doc_json"))
		}},
		{"pointer to map into jsonb", func(e compEnv) {
			e.create(map[string]any{"doc": &map[string]compAddr{"k": {Zip: 4}}})
			e.s.JSONEq(`{"k":{"street":"","zip":4}}`, e.text("doc"))
		}},
		{"[]string into text[]", func(e compEnv) {
			e.insertSQL("tags", []string{"x", "y z"})
			e.s.Equal(`{x,"y z"}`, e.text("tags"))
		}},
		{"named []string into text[]", func(e compEnv) {
			e.insertSQL("tags", compTags{"n1", "n2"})
			e.s.Equal(`{n1,n2}`, e.text("tags"))
			var n int64
			e.s.Require().NoError(e.sqlDB.QueryRowContext(e.ctx, `SELECT count(*) FROM `+e.table+
				` WHERE name = $1 AND tags && $2`, e.row, compTags{"n2"}).Scan(&n))
			e.s.Equal(int64(1), n)
		}},
		{"[]int64 into int8[]", func(e compEnv) {
			e.insertSQL("nums", []int64{1, 2})
			e.s.Equal(`{1,2}`, e.text("nums"))
		}},
		{"[]struct into jsonb", func(e compEnv) {
			e.insertSQL("doc", []compAddr{{Street: "s1"}, {Street: "s2", Zip: 2}})
			e.s.JSONEq(`[{"street":"s1","zip":0},{"street":"s2","zip":2}]`, e.text("doc"))
		}},
		{"[]*struct with nil into jsonb", func(e compEnv) {
			e.insertSQL("doc", []*compAddr{{Street: "p"}, nil})
			e.s.JSONEq(`[{"street":"p","zip":0},null]`, e.text("doc"))
		}},
		{"[]any into json, *[]string into text[]", func(e compEnv) {
			e.insertSQL("doc_json", []any{1.0, "two", nil, map[string]any{"k": true}})
			e.s.JSONEq(`[1,"two",null,{"k":true}]`, e.text("doc_json"))
			e.exec(`UPDATE `+e.table+` SET tags = $1 WHERE name = $2`, &[]string{"ps"}, e.row)
			e.s.Equal(`{ps}`, e.text("tags"))
		}},
		{"gorm Updates(map) with struct values", func(e compEnv) {
			e.create(map[string]any{"note": "n"})
			e.s.Require().NoError(e.byRow().Updates(map[string]any{
				"doc": compAddr{Street: "upd", Zip: 9}, "doc_json": &compAddr{Street: "p"}, "note": "u",
			}).Error)
			e.s.JSONEq(`{"street":"upd","zip":9}`, e.text("doc"))
			e.s.JSONEq(`{"street":"p","zip":0}`, e.text("doc_json"))
			e.s.Equal("u", e.text("note"))
		}},
		{"gorm Update with a typed nil pointer is NULL", func(e compEnv) {
			e.create(map[string]any{"doc": compAddr{Street: "x"}})
			e.s.Require().NoError(e.byRow().Update("doc", (*compAddr)(nil)).Error)
			e.s.Empty(e.text("doc"))
		}},
		{"map predicate with a bytea argument", func(e compEnv) {
			e.create(map[string]any{"doc": compAddr{Street: "q"}, "blob": compBlob()})
			var n int64
			e.s.Require().NoError(e.byRow().
				Where("doc @> ? AND blob = ?", map[string]any{"street": "q"}, compBlob()).Count(&n).Error)
			e.s.Equal(int64(1), n)
			e.s.Require().NoError(e.sqlDB.QueryRowContext(e.ctx, `SELECT count(*) FROM `+e.table+
				` WHERE name = $1 AND doc @> $2`, e.row, []map[string]string{}).Scan(&n))
			e.s.Equal(int64(0), n, "an object does not contain an array")
		}},
		{"raw query with a struct argument", func(e compEnv) {
			var street string
			e.s.Require().NoError(e.sqlDB.QueryRowContext(e.ctx,
				`SELECT $1::jsonb -> 'addr' ->> 'street'`, compositeProfile()).Scan(&street))
			e.s.Equal("main", street)
		}},
		{"transaction with composite and bytea arguments", func(e compEnv) {
			e.s.Require().NoError(e.gdb.Transaction(func(tx *gorm.DB) error {
				if err := tx.Table(e.table).Create(map[string]any{
					"tenant_id": e.tenant, "partition_id": "p", "name": e.row, "doc": compProfile{Name: "tx"},
				}).Error; err != nil {
					return err
				}
				return tx.Table(e.table).Where("name = ?", e.row).Update("blob", compBlob()).Error
			}))
			e.s.Equal("tx", e.text("doc ->> 'name'"))
			e.s.Equal(`\x005c7827ff`, e.text("blob"), "bytea unchanged")
		}},
		{"bytea and json.RawMessage unchanged", func(e compEnv) {
			e.create(map[string]any{"blob": compBlob(), "doc": json.RawMessage(`{"r":1}`)})
			e.s.Equal(`\x005c7827ff`, e.text("blob"))
			e.s.JSONEq(`{"r":1}`, e.text("doc"))
		}},
	}
}

// TestCompositeParameters binds composite values in every exec mode,
// direct and behind transaction-mode PgBouncer, with the RLS provider (bound
// statements) and without one (unbound statements).
func (s *PoolerSuite) TestCompositeParameters() {
	s.ensureCompositeTables()
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			for _, bound := range []bool{true, false} {
				prefix := target.name + "/" + mode + "/unbound"
				var prov *tenpg.Provider
				table := "composite_plain"
				if bound {
					prefix = target.name + "/" + mode + "/bound"
					prov = tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed))
					table = "composite_docs"
				}
				db := s.open(withExecMode(target.dsn, mode), prov, dialect.ConnectionOptions{MaxOpen: 2}, false)
				sqlDB, err := db.DB()
				s.Require().NoError(err)
				tenant := "comp-" + prefix
				for _, tc := range compositeCases() {
					s.Run(prefix+"/"+tc.name, func() {
						ctx := claimsFor(tenant)
						tc.run(compEnv{s: s, ctx: ctx, gdb: db.WithContext(ctx), sqlDB: sqlDB,
							table: table, tenant: tenant, row: prefix + "/" + tc.name})
					})
				}
			}
		}
	}
}
