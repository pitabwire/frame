package postgres_test

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pitabwire/frame/v3/datastore/dialect"
	dialectpg "github.com/pitabwire/frame/v3/datastore/dialect/postgres"
	"github.com/pitabwire/frame/v3/tenancy"
	tenpg "github.com/pitabwire/frame/v3/tenancy/postgres"
	"gorm.io/gorm"
)

func (s *PoolerSuite) setupLeakProcedure(admin *sql.DB) {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS leak_log (label text, n bigint)`,
		`GRANT SELECT, INSERT, DELETE ON leak_log TO ` + poolerAppUser,
		`CREATE OR REPLACE PROCEDURE leak_proc(lbl text) LANGUAGE plpgsql AS $$
		 BEGIN
		   INSERT INTO leak_log SELECT lbl || ':before', count(*) FROM pooler_rows;
		   COMMIT;
		   INSERT INTO leak_log SELECT lbl || ':after', count(*) FROM pooler_rows;
		 END $$`,
		`GRANT EXECUTE ON PROCEDURE leak_proc(text) TO ` + poolerAppUser,
		`DELETE FROM leak_log`,
	} {
		_, err := admin.Exec(q)
		s.Require().NoError(err, q)
	}
}

// A bound CALL/DO whose body COMMITs must fail instead of running the rest
// of the body outside the binding (where stale session values could match).
func (s *PoolerSuite) TestCommitInsideProcedureIsRejected() {
	admin := s.adminDB()
	s.setupLeakProcedure(admin)
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		for _, mode := range []string{"exec", "cache_statement", "simple_protocol"} {
			s.Run(target.name+"/"+mode, func() {
				db := s.open(withExecMode(target.dsn, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
					dialect.ConnectionOptions{MaxOpen: 2}, false)
				ctx := claimsFor(tenantName(1))
				for _, q := range []string{
					"CALL leak_proc('call')",
					`DO $$BEGIN INSERT INTO leak_log SELECT 'do:before', count(*) FROM pooler_rows; COMMIT;
					 INSERT INTO leak_log SELECT 'do:after', count(*) FROM pooler_rows; END$$`,
					"SELECT 1; CALL leak_proc('multi')",
				} {
					s.Require().Error(db.WithContext(ctx).Exec(q).Error, q)
				}
				var rows []string
				s.Require().Error(db.WithContext(ctx).Raw("CALL leak_proc('query')").Scan(&rows).Error)
				s.Require().Error(db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					return tx.Exec("CALL leak_proc('in-tx')").Error
				}))
				// A procedure without transaction control still works bound.
				s.Require().NoError(db.WithContext(ctx).Exec("DO $$BEGIN PERFORM 1; END$$").Error)
			})
		}
	}
	var leaked int64
	s.Require().NoError(admin.QueryRow("SELECT count(*) FROM leak_log").Scan(&leaked))
	s.Zero(leaked, "no procedure body may have committed")
}

// Session-level app.* values (left by old Frame versions, or set via the
// unbound connection) never make rows visible: the policy requires a
// binding stamped for the current transaction.
func (s *PoolerSuite) TestStaleSessionStateNeverMatches() {
	for _, target := range []struct{ name, dsn string }{{"direct", s.direct}, {"pgbouncer-transaction", s.txnPooler}} {
		s.Run(target.name, func() {
			// "old pod": session-level binding, never cleared.
			old := s.open(target.dsn, nil, dialect.ConnectionOptions{MaxOpen: 4}, false)
			for range 8 {
				s.Require().NoError(old.Exec("SELECT set_config('app.tenant_id','tenant-3',false), " +
					"set_config('app.tenancy_global','1',false), " +
					"set_config('app.tenancy_tx', (extract(epoch from transaction_timestamp()))::text, false)").Error)
			}
			var n int64
			s.Require().NoError(old.Model(&poolerRow{}).Count(&n).Error)
			// A session-level stamp equals transaction_timestamp() only within the
			// message that set it (one simple-Query message is one transaction),
			// so it matches nothing in later messages.
			s.Zero(n, "session-level values, even with a stamp, match nothing in later messages")

			db := s.open(target.dsn, tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 1}, false)
			s.Require().NoError(db.WithContext(claimsFor(tenantName(1))).Model(&poolerRow{}).Count(&n).Error)
			s.Equal(int64(poolerRowsPerTenant), n, "bound statements see only their own tenant")
		})
	}
}

// Migration patches commonly wrap themselves in BEGIN; ... COMMIT; (e.g.
// service-payment ledger 20170607001_create_preliminary_functions.up.sql).
// Under a match-all binding they run with simple-query semantics, and the
// marker still applies to their statements.
func (s *PoolerSuite) TestMigrationPatchWithTransactionControl() {
	patch := `--- Copyright header
---

BEGIN;

-- source: http://example.invalid/base36
CREATE OR REPLACE FUNCTION v12_base36(IN digits bigint, IN min_width int = 0)
  RETURNS varchar AS $$
        DECLARE
			chars char[];
			ret varchar;
		BEGIN
		chars := ARRAY['0','1','2'];
		ret := '';
		IF min_width > 0 THEN
			ret := lpad(ret, min_width, '0');
		END IF;
		RETURN ret;
		END;
$$ LANGUAGE plpgsql IMMUTABLE;

UPDATE pooler_rows SET name = name;

COMMIT;
`
	admin := s.adminDSNFor(s.direct)
	for _, mode := range execModes {
		s.Run(mode, func() {
			db := s.open(withExecMode(admin, mode), tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
				dialect.ConnectionOptions{MaxOpen: 2}, false)
			ctx := tenancy.WithFrameworkMigration(context.Background())
			res := db.WithContext(ctx).Exec(patch)
			s.Require().NoError(res.Error)
			var fn int64
			s.Require().NoError(db.WithContext(ctx).Raw("SELECT count(*) FROM pg_proc WHERE proname = 'v12_base36'").
				Scan(&fn).Error)
			s.Equal(int64(1), fn)

			// Under claims the same transaction control is still refused.
			err := db.WithContext(claimsFor(tenantName(1))).Exec(patch).Error
			s.Require().ErrorIs(err, dialectpg.ErrTransactionControlInBoundExec, "%v", err)
		})
	}
}

// The splitter assumes standard_conforming_strings=on (as pgx's simple
// protocol does); multi-statement Exec refuses to run otherwise.
func (s *PoolerSuite) TestMultiStatementRequiresStandardConformingStrings() {
	dsn := s.direct + "&standard_conforming_strings=off"
	db := s.open(
		dsn,
		tenpg.New(tenpg.WithSecurityMode(tenancy.ModeFailClosed)),
		dialect.ConnectionOptions{MaxOpen: 1},
		false,
	)
	ctx := claimsFor(tenantName(1))
	err := db.WithContext(ctx).Exec(`SELECT 'a\'; SELECT 1'; SELECT 2`).Error
	s.Require().ErrorIs(err, dialectpg.ErrStandardConformingStringsRequired, fmt.Sprint(err))
	s.Require().
		NoError(db.WithContext(ctx).Exec("UPDATE pooler_rows SET name = name").Error, "single statements still work")
}
