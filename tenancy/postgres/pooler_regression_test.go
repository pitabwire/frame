package postgres_test

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

// bytesJSON is the common custom JSON column type whose Value returns the
// json.Marshal output as []byte.
//
//nolint:recvcheck // Value needs a value receiver to be reachable from bound values; Scan must mutate.
type bytesJSON map[string]any

func (j bytesJSON) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil //nolint:nilnil // a nil map is SQL NULL
	}
	return json.Marshal(map[string]any(j))
}

func (j *bytesJSON) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*j = nil
		return nil
	case []byte:
		return json.Unmarshal(v, (*map[string]any)(j))
	case string:
		return json.Unmarshal([]byte(v), (*map[string]any)(j))
	default:
		return fmt.Errorf("bytesJSON: cannot scan %T", src)
	}
}

// regressionDoc is an RLS-enrolled table with json, jsonb and bytea columns.
type regressionDoc struct {
	ID          int64           `gorm:"primaryKey"`
	TenantID    string          `gorm:"column:tenant_id"`
	PartitionID string          `gorm:"column:partition_id"`
	Name        string          `gorm:"uniqueIndex"`
	Doc         bytesJSON       `gorm:"type:jsonb"`
	DocJSON     bytesJSON       `gorm:"type:json"`
	RawDoc      []byte          `gorm:"type:jsonb"`
	RawMsg      json.RawMessage `gorm:"type:jsonb"`
	Blob        []byte          `gorm:"type:bytea"`
}

func (regressionDoc) TableName() string { return "regression_docs" }

// ensureRegressionTable creates regression_docs (owned by the admin role,
// RLS-enrolled, granted to the app role). Idempotent.
func (s *PoolerSuite) ensureRegressionTable() {
	ctx := s.T().Context()
	adminDB := s.open(s.admin, nil, dialect.ConnectionOptions{MaxOpen: 2}, false)
	s.Require().NoError(adminDB.AutoMigrate(&regressionDoc{}))
	s.Require().NoError(tenpg.New().Install(ctx, adminDB, []tenancy.ModelInfo{
		{Table: "regression_docs", TenantColumn: "tenant_id", PartitionColumn: "partition_id"},
	}))
	s.Require().NoError(adminDB.Exec(
		"GRANT SELECT, INSERT, UPDATE, DELETE ON regression_docs TO " + poolerAppUser).Error)
	s.Require().NoError(adminDB.Exec(
		"GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO " + poolerAppUser).Error)
}

func regressionTargets(s *PoolerSuite) []struct{ name, dsn string } {
	return []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}}
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// A gorm nested transaction whose inner statement fails rolls back to its
// savepoint, and the outer transaction carries on reading and writing under
// RLS as the unprivileged role. ROLLBACK TO SAVEPOINT must reach the server
// in the aborted transaction, so it cannot be preceded by the binding.
func (s *PoolerSuite) TestNestedTransactionRollbackAfterFailedStatement() {
	s.ensureRegressionTable()
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode),
					tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				tenant := "sp-" + target.name + "-" + mode
				ctx := claimsFor(tenant)
				doc := func(name string) *regressionDoc {
					return &regressionDoc{TenantID: tenant, PartitionID: "p", Name: tenant + "/" + name}
				}

				err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					return s.nestedRollbackScenario(tx, tenant, doc)
				})
				s.Require().NoError(err)

				var names []string
				s.Require().NoError(db.WithContext(ctx).Model(&regressionDoc{}).Order("name").
					Pluck("name", &names).Error)
				s.Equal([]string{tenant + "/a", tenant + "/b"}, names)

				var other int64
				s.Require().NoError(db.WithContext(claimsFor(tenant + "-other")).
					Model(&regressionDoc{}).Count(&other).Error)
				s.Zero(other, "rows stay isolated")
			})
		}
	}
}

// nestedRollbackScenario runs inside the outer transaction: it writes a,
// lets a nested level fail and roll back, then reads and writes b.
func (s *PoolerSuite) nestedRollbackScenario(
	tx *gorm.DB, tenant string, doc func(string) *regressionDoc,
) error {
	if err := tx.Create(doc("a")).Error; err != nil {
		return err
	}
	innerErr := tx.Transaction(func(inner *gorm.DB) error {
		return s.innerRollbackLevel(inner, doc)
	})
	s.Require().Error(innerErr)
	s.Equal("23505", sqlState(innerErr), "inner statement error, got %v", innerErr)

	var names []string
	if err := tx.Model(&regressionDoc{}).Order("name").Pluck("name", &names).Error; err != nil {
		return fmt.Errorf("read after rollback to savepoint: %w", err)
	}
	s.Equal([]string{tenant + "/a"}, names)

	var bound string
	if err := tx.Raw("SELECT current_setting('app.tenant_id', true)").Scan(&bound).Error; err != nil {
		return err
	}
	s.Equal(tenant, bound, "statements after ROLLBACK TO SAVEPOINT stay bound")
	return tx.Create(doc("b")).Error
}

// innerRollbackLevel is the middle level: it writes, lets a deeper level
// fail and roll back, reads, and finally fails itself (duplicate a).
func (s *PoolerSuite) innerRollbackLevel(inner *gorm.DB, doc func(string) *regressionDoc) error {
	if err := inner.Create(doc("inner")).Error; err != nil {
		return err
	}
	deepErr := inner.Transaction(func(deep *gorm.DB) error {
		return deep.Create(doc("a")).Error
	})
	s.Require().Error(deepErr)
	s.Equal("23505", sqlState(deepErr), "deep: %v", deepErr)
	var n int64
	if err := inner.Model(&regressionDoc{}).Count(&n).Error; err != nil {
		return err
	}
	s.Equal(int64(2), n, "inner level sees a and inner after the deep rollback")
	return inner.Create(doc("a")).Error
}

// Transaction control sent as raw SQL works in an aborted transaction, and
// the connection is bound again afterwards.
func (s *PoolerSuite) TestRawTransactionControlInAbortedTransaction() {
	s.ensureRegressionTable()
	for _, target := range regressionTargets(s) {
		for _, mode := range execModes {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode),
					tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				sqlDB, err := db.DB()
				s.Require().NoError(err)
				tenant := "raw-" + target.name + "-" + mode
				ctx := claimsFor(tenant)
				conn, err := sqlDB.Conn(ctx)
				s.Require().NoError(err)
				defer conn.Close()

				exec := func(q string, args ...any) error {
					_, execErr := conn.ExecContext(ctx, q, args...)
					return execErr
				}
				count := func() int64 {
					var n int64
					s.Require().NoError(conn.QueryRowContext(ctx, "SELECT count(*) FROM regression_docs").Scan(&n))
					return n
				}
				insert := "INSERT INTO regression_docs (tenant_id, partition_id, name) VALUES ($1, 'p', $2)"
				failing := "INSERT INTO regression_docs (id, tenant_id, partition_id, name) VALUES (1/0, $1, 'p', $2)"

				s.Require().NoError(exec("BEGIN"))
				s.Require().NoError(exec(insert, tenant, tenant+"/a"))
				s.Require().NoError(exec("SAVEPOINT sp1"))
				s.Require().NoError(exec(insert, tenant, tenant+"/b"))
				s.Require().NoError(exec("savepoint  sp2"))
				s.Equal("22012", sqlState(exec(failing, tenant, tenant+"/x")))
				s.Equal("25P02", sqlState(exec(insert, tenant, tenant+"/y")),
					"an aborted transaction accepts only rollback")
				s.Require().NoError(exec("/* c */ ROLLBACK TO sp2"))
				s.Equal(int64(2), count())
				s.Require().NoError(exec("RELEASE SAVEPOINT sp2"))
				s.Equal("22012", sqlState(exec(failing, tenant, tenant+"/x")))
				s.Require().NoError(exec("ROLLBACK TO SAVEPOINT sp1"))
				s.Equal(int64(1), count(), "b rolled back with sp1, a kept, still bound")
				s.Require().NoError(exec("RELEASE sp1"))
				s.Require().NoError(exec(insert, tenant, tenant+"/c"))
				s.Require().NoError(exec("COMMIT"))
				s.Equal(int64(2), count())

				// Aborted without a savepoint: ROLLBACK ends it, COMMIT reports it.
				s.Require().NoError(exec("BEGIN"))
				s.Equal("22012", sqlState(exec(failing, tenant, tenant+"/x")))
				s.Require().NoError(exec("ROLLBACK"))
				s.Equal(int64(2), count())
				s.Require().NoError(exec("START TRANSACTION"))
				s.Equal("22012", sqlState(exec(failing, tenant, tenant+"/x")))
				s.Require().NoError(exec("COMMIT"))
				s.Equal(int64(2), count())

				// database/sql transaction: Rollback after a failure.
				tx, err := conn.BeginTx(ctx, nil)
				s.Require().NoError(err)
				_, err = tx.ExecContext(ctx, failing, tenant, tenant+"/x")
				s.Equal("22012", sqlState(err))
				s.Require().NoError(tx.Rollback())
				s.Equal(int64(2), count())
			})
		}
	}
}

// Only a single statement is sent without the binding: text that starts
// with transaction control, or arrives in a failed transaction, and holds
// further statements keeps the bound path, so nothing after the first
// statement can run unbound or skip the multi-statement guards.
func (s *PoolerSuite) TestUnboundPathTakesSingleStatementsOnly() {
	s.ensureRegressionTable()
	db := s.open(s.direct, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 2}, false)
	sqlDB, err := db.DB()
	s.Require().NoError(err)
	ctx := claimsFor(tenantName(1))
	conn, err := sqlDB.Conn(ctx)
	s.Require().NoError(err)
	defer conn.Close()

	for _, q := range []string{
		"COMMIT; SELECT 1",
		"SAVEPOINT a; DECLARE c CURSOR WITH HOLD FOR SELECT * FROM pooler_rows",
		"ROLLBACK TO SAVEPOINT a; DELETE FROM pooler_rows",
		"BEGIN; INSERT INTO pooler_rows (tenant_id, partition_id, name) VALUES ('tenant-1', 'p', 'x')",
		"/* c */ release a ; select 1",
	} {
		_, err = conn.ExecContext(ctx, "BEGIN")
		s.Require().NoError(err)
		_, err = conn.ExecContext(ctx, "SAVEPOINT a")
		s.Require().NoError(err)
		_, err = conn.ExecContext(ctx, q)
		s.Require().True(errors.Is(err, dialectpg.ErrTransactionControlInBoundExec) ||
			errors.Is(err, dialectpg.ErrSessionPersistentDataInBoundExec), "%s: %v", q, err)
		_, err = conn.ExecContext(ctx, "ROLLBACK")
		s.Require().NoError(err)
	}

	// Failed transaction: a rollback followed by more text is not sent
	// unbound; the transaction stays failed until a lone rollback.
	_, err = conn.ExecContext(ctx, "BEGIN")
	s.Require().NoError(err)
	_, err = conn.ExecContext(ctx, "SAVEPOINT a")
	s.Require().NoError(err)
	_, err = conn.ExecContext(ctx, "SELECT 1/0")
	s.Require().Error(err)
	_, err = conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT a; SELECT count(*) FROM pooler_rows")
	s.Require().ErrorIs(err, dialectpg.ErrTransactionControlInBoundExec)
	var n int64
	s.Require().Error(conn.QueryRowContext(ctx, "ROLLBACK TO SAVEPOINT a; SELECT count(*) FROM pooler_rows").Scan(&n))
	_, err = conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT a")
	s.Require().NoError(err)
	s.Require().NoError(conn.QueryRowContext(ctx, "SELECT count(*) FROM pooler_rows").Scan(&n))
	s.Equal(int64(poolerRowsPerTenant), n)
	_, err = conn.ExecContext(ctx, "ROLLBACK")
	s.Require().NoError(err)

	// Trailing semicolons and comments are still one statement.
	for _, q := range []string{"BEGIN;", "SAVEPOINT a ; -- note", "ROLLBACK;"} {
		_, err = conn.ExecContext(ctx, q)
		s.Require().NoError(err, q)
	}
}
