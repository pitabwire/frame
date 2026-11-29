package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/pitabwire/util"
	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/tenancy"
)

// Install implements tenancy.Provider. It is idempotent and lock-minimal:
// it reads the catalog first and changes only what differs from the wanted
// state, so a re-run against an installed database issues no DDL and takes
// no lock that conflicts with readers or writers. Every deploy runs it
// while traffic is live; ALTER TABLE and CREATE/ALTER/DROP POLICY take
// ACCESS EXCLUSIVE, which would queue behind every open transaction on the
// table and stall every statement queued behind it.
func (p *Provider) Install(ctx context.Context, db *gorm.DB, models []tenancy.ModelInfo) error {
	if db == nil {
		return errors.New("tenancy/postgres: nil db")
	}
	for _, fn := range []sqlFunction{appTenancyBoundFn, appTenancyMatchesFn} {
		if err := installFunction(db, fn); err != nil {
			return fmt.Errorf("install %s: %w", fn.name, err)
		}
	}
	for _, m := range models {
		if err := p.applyTenancyPolicy(ctx, db, m); err != nil {
			return fmt.Errorf("enable RLS on %s: %w", m.Table, err)
		}
	}
	return nil
}

// sqlFunction is a helper function Install owns. body is stored verbatim
// in pg_proc.prosrc, so the installed definition compares exactly.
type sqlFunction struct {
	name       string
	args       string // as pg_get_function_identity_arguments renders them
	returns    string
	language   string
	volatility string // pg_proc.provolatile: "i", "s" or "v"
	body       string
}

func (f sqlFunction) createSQL() string {
	volatility := map[string]string{"i": "IMMUTABLE", "s": "STABLE", "v": "VOLATILE"}[f.volatility]
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s(%s) RETURNS %s AS $$%s$$ LANGUAGE %s %s",
		f.name, f.args, f.returns, f.body, f.language, volatility)
}

type functionState struct {
	Body            string `gorm:"column:body"`
	Language        string `gorm:"column:language"`
	Volatility      string `gorm:"column:volatility"`
	Returns         string `gorm:"column:returns"`
	SecurityDefiner bool   `gorm:"column:security_definer"`
	Strict          bool   `gorm:"column:strict"`
	NoConfig        bool   `gorm:"column:no_config"`
}

func (f sqlFunction) matches(st functionState) bool {
	return st.Body == f.body && st.Language == f.language && st.Volatility == f.volatility &&
		st.Returns == f.returns && !st.SecurityDefiner && !st.Strict && st.NoConfig
}

// installFunction replaces the function only when its installed definition
// differs, avoiding a pg_proc rewrite (and the invalidation of every cached
// plan that uses it) on each migrate.
func installFunction(db *gorm.DB, f sqlFunction) error {
	var installed []functionState
	if err := db.Raw(functionStateSQL, f.name, f.args).Scan(&installed).Error; err != nil {
		return fmt.Errorf("read definition: %w", err)
	}
	if len(installed) == 1 && f.matches(installed[0]) {
		return nil
	}
	return db.Exec(f.createSQL()).Error
}

// tableState is a table's RLS flags and Frame's policy on it.
type tableState struct {
	RelOID           int64   `gorm:"column:rel_oid"`
	RowSecurity      bool    `gorm:"column:row_security"`
	ForceRowSecurity bool    `gorm:"column:force_row_security"`
	HasPolicy        bool    `gorm:"column:has_policy"`
	PolicyCmd        string  `gorm:"column:policy_cmd"`
	PolicyPermissive bool    `gorm:"column:policy_permissive"`
	PolicyPublic     bool    `gorm:"column:policy_public"`
	PolicyUsing      *string `gorm:"column:policy_using"`
	PolicyCheck      *string `gorm:"column:policy_check"`
	HasStaging       bool    `gorm:"column:has_staging"`
}

// policyExprs is a policy's USING and WITH CHECK expressions as
// pg_get_expr renders them.
type policyExprs struct {
	Using string `gorm:"column:policy_using"`
	Check string `gorm:"column:policy_check"`
}

// policyShapeOK reports whether the policy is FOR ALL, permissive and
// applies to PUBLIC: the attributes ALTER POLICY cannot change, plus roles.
func (st tableState) policyShapeOK() bool {
	return st.PolicyCmd == "*" && st.PolicyPermissive && st.PolicyPublic
}

// policyMatches reports whether Frame's policy exists exactly as wanted.
// want is nil when the wanted expressions could not be rendered.
func (st tableState) policyMatches(want *policyExprs) bool {
	return st.HasPolicy && st.policyShapeOK() && want != nil &&
		st.PolicyUsing != nil && *st.PolicyUsing == want.Using &&
		st.PolicyCheck != nil && *st.PolicyCheck == want.Check
}

// current reports whether the table needs no change at all.
func (st tableState) current(want *policyExprs) bool {
	return st.RowSecurity && st.ForceRowSecurity && !st.HasStaging && st.policyMatches(want)
}

func readTableState(db *gorm.DB, quotedTable string) (tableState, error) {
	var rows []tableState
	if err := db.Raw(tableStateSQL, quotedTable).Scan(&rows).Error; err != nil {
		return tableState{}, fmt.Errorf("read RLS state: %w", err)
	}
	if len(rows) != 1 {
		return tableState{}, fmt.Errorf("table %s not found", quotedTable)
	}
	return rows[0], nil
}

// errProbeRollback ends the probe transaction; it is never returned.
var errProbeRollback = errors.New("tenancy/postgres: probe rollback")

// wantedPolicyExprs renders the wanted policy on a temporary copy of the
// table's columns, so the result compares exactly with pg_get_expr of the
// installed policy (see createProbeTable). It takes ACCESS SHARE on the
// table only, which conflicts with no reader or writer.
func wantedPolicyExprs(db *gorm.DB, quotedTable, expr string) (*policyExprs, error) {
	var rendered []policyExprs
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf(createProbeTable, quotedTable)).Error; err != nil {
			return err
		}
		probe := "pg_temp." + policyProbeTable
		if err := tx.Exec(fmt.Sprintf(createPolicy, tenancyPolicyName, probe, expr, expr)).Error; err != nil {
			return err
		}
		if err := tx.Raw(probeExprSQL).Scan(&rendered).Error; err != nil {
			return err
		}
		// Dropped explicitly as well: with nested transactions disabled the
		// rollback below is not a savepoint and would leave it behind.
		if err := tx.Exec(dropProbeTable).Error; err != nil {
			return err
		}
		return errProbeRollback
	})
	if !errors.Is(err, errProbeRollback) {
		return nil, err
	}
	if len(rendered) != 1 {
		return nil, errors.New("probe policy not found")
	}
	return &rendered[0], nil
}

func (p *Provider) applyTenancyPolicy(ctx context.Context, db *gorm.DB, m tenancy.ModelInfo) error {
	quote := func(s string) string {
		if p.adapter != nil {
			return p.adapter.QuoteIdentifier(s)
		}
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	quoted := quote(m.Table)
	expr := fmt.Sprintf(policyExpr, quote(m.TenantColumn), quote(m.PartitionColumn))

	st, err := readTableState(db, quoted)
	if err != nil {
		return err
	}
	var want *policyExprs
	if st.HasPolicy {
		want, err = wantedPolicyExprs(db, quoted, expr)
		if err != nil {
			// Without the rendered expressions the policy cannot be
			// compared, so it is replaced: correct, but it takes the lock.
			util.Log(ctx).WithError(err).WithField("table", m.Table).
				Warn("tenancy install: could not render the wanted policy; replacing it")
		}
	}
	if st.current(want) {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		return reconcileTable(tx, quoted, expr, want)
	})
}

// reconcileTable brings the table to the wanted state under ACCESS
// EXCLUSIVE, taken first so concurrent installs serialize and the state
// read under it is final. The policy is changed in place (ALTER POLICY) or,
// when an attribute ALTER POLICY cannot change differs, the replacement is
// created under a staging name before the old policy is dropped. Either
// way the transaction commits the new policy atomically: no session ever
// sees the table without it.
func reconcileTable(tx *gorm.DB, quoted, expr string, want *policyExprs) error {
	if err := tx.Exec(fmt.Sprintf(lockTable, quoted)).Error; err != nil {
		return err
	}
	st, err := readTableState(tx, quoted)
	if err != nil {
		return err
	}
	var stmts []string
	if !st.RowSecurity {
		stmts = append(stmts, fmt.Sprintf(alterEnableRLS, quoted))
	}
	if !st.ForceRowSecurity {
		stmts = append(stmts, fmt.Sprintf(alterForceRLS, quoted))
	}
	if st.HasStaging {
		stmts = append(stmts, fmt.Sprintf("DROP POLICY %s ON %s", tenancyPolicyStaging, quoted))
	}
	switch {
	case !st.HasPolicy:
		stmts = append(stmts, fmt.Sprintf(createPolicy, tenancyPolicyName, quoted, expr, expr))
	case st.policyMatches(want):
	case st.PolicyCmd == "*" && st.PolicyPermissive:
		stmts = append(stmts, fmt.Sprintf(alterPolicy, quoted, expr, expr))
	default:
		stmts = append(stmts,
			fmt.Sprintf(createPolicy, tenancyPolicyStaging, quoted, expr, expr),
			fmt.Sprintf(dropPolicy, quoted),
			fmt.Sprintf(renamePolicy, quoted),
		)
	}
	for _, sql := range stmts {
		if execErr := tx.Exec(sql).Error; execErr != nil {
			return execErr
		}
	}
	return nil
}
