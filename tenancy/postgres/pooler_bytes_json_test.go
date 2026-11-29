package postgres_test

import (
	"encoding/json"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// A driver.Valuer returning []byte (json.Marshal output) and plain []byte /
// json.RawMessage values bind to json and jsonb columns, while []byte still
// binds to bytea, in every exec mode, direct and behind PgBouncer.
func (s *PoolerSuite) TestBytesJSONParameters() {
	s.ensureRegressionTable()
	blob := []byte{0x00, 0x01, '\\', 'x', '\'', 0xff, '{'}
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode),
					tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				tenant := "json-" + target.name + "-" + mode
				ctx := claimsFor(tenant)
				gdb := db.WithContext(ctx)

				row := &regressionDoc{
					TenantID: tenant, PartitionID: "p", Name: tenant + "/a",
					Doc:     bytesJSON{"k": "v", "n": float64(1)},
					DocJSON: bytesJSON{"j": true},
					RawDoc:  []byte(`{"raw": 1}`),
					RawMsg:  json.RawMessage(`{"msg": "m"}`),
					Blob:    blob,
				}
				s.Require().NoError(gdb.Create(row).Error)
				s.Require().NoError(gdb.Model(row).Update("doc", bytesJSON{"k": "v2"}).Error)
				s.Require().NoError(gdb.Model(row).Updates(map[string]any{
					"doc_json": bytesJSON{"j": false}, "raw_doc": []byte(`{"raw": 2}`),
				}).Error)

				var n int64
				s.Require().NoError(gdb.Model(&regressionDoc{}).
					Where("doc @> ?", []byte(`{"k":"v2"}`)).Count(&n).Error)
				s.Equal(int64(1), n, "[]byte jsonb predicate")
				s.Require().NoError(gdb.Model(&regressionDoc{}).
					Where("blob = ?", blob).Count(&n).Error)
				s.Equal(int64(1), n, "[]byte bytea predicate")

				var got regressionDoc
				s.Require().NoError(gdb.First(&got, row.ID).Error)
				s.Equal("v2", got.Doc["k"])
				s.Equal(false, got.DocJSON["j"])
				s.JSONEq(`{"raw": 2}`, string(got.RawDoc))
				s.JSONEq(`{"msg": "m"}`, string(got.RawMsg))
				s.Equal(blob, got.Blob)

				s.Require().NoError(gdb.Transaction(func(tx *gorm.DB) error {
					return tx.Create(&regressionDoc{
						TenantID: tenant, PartitionID: "p", Name: tenant + "/tx",
						Doc: bytesJSON{"in": "tx"}, Blob: blob,
					}).Error
				}))

				sqlDB, err := db.DB()
				s.Require().NoError(err)
				var text string
				s.Require().NoError(sqlDB.QueryRowContext(ctx,
					"SELECT $1::jsonb ->> 'q'", bytesJSON{"q": "direct"}).Scan(&text))
				s.Equal("direct", text)
				stmt, err := sqlDB.PrepareContext(ctx, "SELECT $1::jsonb ->> 'q'")
				s.Require().NoError(err)
				defer stmt.Close()
				s.Require().NoError(stmt.QueryRowContext(ctx, []byte(`{"q":"prepared"}`)).Scan(&text))
				s.Equal("prepared", text)
			})
		}
	}
}
