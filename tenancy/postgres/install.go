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
//
// Every relation that inherits from an enrolled table (its partitions, at
// any depth, and plain inheritance children) gets the same RLS flags and
// policy, re-checked on every run so partitions added since are covered.
// Install refuses other PERMISSIVE policies on any of them (see
// ErrPermissivePolicyConflict and WithAllowOtherPermissivePolicies).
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
	Leakproof       bool   `gorm:"column:leakproof"`
	NoConfig        bool   `gorm:"column:no_config"`
}

func (f sqlFunction) matches(st functionState) bool {
	return st.Body == f.body && st.Language == f.language && st.Volatility == f.volatility &&
		st.Returns == f.returns && !st.SecurityDefiner && !st.Strict && !st.Leakproof && st.NoConfig
}

func (f sqlFunction) installed(db *gorm.DB) (bool, error) {
	var rows []functionState
	if err := db.Raw(functionStateSQL, f.name, f.args).Scan(&rows).Error; err != nil {
		return false, fmt.Errorf("read definition: %w", err)
	}
	return len(rows) == 1 && f.matches(rows[0]), nil
}

// installFunction replaces the function only when its installed definition
// differs, avoiding a pg_proc rewrite (and the invalidation of every cached
// plan that uses it) on each migrate. A replacement is serialized with
// other installs and re-checked under the lock.
func installFunction(db *gorm.DB, f sqlFunction) error {
	ok, err := f.installed(db)
	if err != nil || ok {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if lockErr := tx.Exec("SELECT pg_advisory_xact_lock(?)", installFunctionsLock).Error; lockErr != nil {
			return lockErr
		}
		if ok, err = f.installed(tx); err != nil || ok {
			return err
		}
		return tx.Exec(f.createSQL()).Error
	})
}

// tableState is a relation's RLS flags and the policies on it.
type tableState struct {
	RowSecurity      bool    `gorm:"column:row_security"`
	ForceRowSecurity bool    `gorm:"column:force_row_security"`
	HasPolicy        bool    `gorm:"column:has_policy"`
	PolicyCmd        string  `gorm:"column:policy_cmd"`
	PolicyPermissive bool    `gorm:"column:policy_permissive"`
	PolicyPublic     bool    `gorm:"column:policy_public"`
	PolicyUsing      *string `gorm:"column:policy_using"`
	PolicyCheck      *string `gorm:"column:policy_check"`
	HasStaging       bool    `gorm:"column:has_staging"`
	OtherPermissive  *string `gorm:"column:other_permissive"`
}

// policyExprs is a policy's USING and WITH CHECK expressions as
// pg_get_expr renders them.
type policyExprs struct {
	Using string `gorm:"column:policy_using"`
	Check string `gorm:"column:policy_check"`
}

// inspection is a relation's state together with the wanted policy
// expressions, both read in one transaction on one connection so they
// render under the same search_path. want is nil when Frame's policy does
// not exist or the wanted expressions could not be rendered.
type inspection struct {
	tableState

	want *policyExprs
}

// policyShapeOK reports whether the policy is FOR ALL, permissive and
// applies to PUBLIC: the attributes ALTER POLICY cannot change, plus roles.
func (st tableState) policyShapeOK() bool {
	return st.PolicyCmd == "*" && st.PolicyPermissive && st.PolicyPublic
}

// policyMatches reports whether Frame's policy exists exactly as wanted.
func (in inspection) policyMatches() bool {
	return in.HasPolicy && in.policyShapeOK() && in.want != nil &&
		in.PolicyUsing != nil && *in.PolicyUsing == in.want.Using &&
		in.PolicyCheck != nil && *in.PolicyCheck == in.want.Check
}

// current reports whether the relation needs no change at all.
func (in inspection) current() bool {
	return in.RowSecurity && in.ForceRowSecurity && !in.HasStaging && in.policyMatches()
}

func readTableState(db *gorm.DB, rel string) (tableState, error) {
	var rows []tableState
	if err := db.Raw(tableStateSQL, rel).Scan(&rows).Error; err != nil {
		return tableState{}, fmt.Errorf("read RLS state: %w", err)
	}
	if len(rows) != 1 {
		return tableState{}, fmt.Errorf("table %s not found", rel)
	}
	return rows[0], nil
}

// inspect reads the relation's state on tx and, when Frame's policy exists
// and want is nil, renders the wanted expressions on tx too.
func inspect(ctx context.Context, tx *gorm.DB, rel, expr string, want *policyExprs) (inspection, error) {
	st, err := readTableState(tx, rel)
	if err != nil {
		return inspection{}, err
	}
	in := inspection{tableState: st, want: want}
	if st.HasPolicy && want == nil {
		in.want = renderWanted(ctx, tx, rel, expr)
	}
	return in, nil
}

// renderWanted renders the wanted expressions on rel. A rendering failure
// is confined to a savepoint and yields nil: the policy is then replaced,
// which is correct but takes the lock.
func renderWanted(ctx context.Context, tx *gorm.DB, rel, expr string) *policyExprs {
	want, err := wantedPolicyExprs(tx, rel, expr)
	if err != nil {
		util.Log(ctx).WithError(err).WithField("table", rel).
			Warn("tenancy install: could not render the wanted policy (the role needs TEMP); replacing it")
	}
	return want
}

// ErrPermissivePolicyConflict reports PERMISSIVE policies other than
// Frame's on an enrolled table or one of its partitions. Postgres ORs
// permissive policies, so any of them can admit other tenants' rows. See
// WithAllowOtherPermissivePolicies.
var ErrPermissivePolicyConflict = errors.New("tenancy/postgres: other permissive policies " +
	"would void tenant isolation; drop them, recreate them AS RESTRICTIVE, " +
	"or opt out with WithAllowOtherPermissivePolicies(true)")

// ErrUnsecurablePartition reports a partition of an enrolled table that
// cannot carry row-level security. See WithAllowUnsecurablePartitions.
var ErrUnsecurablePartition = errors.New("tenancy/postgres: partition cannot carry row-level security " +
	"and is not isolated when queried directly; move its rows to an ordinary partition, detach it, " +
	"or opt out with WithAllowUnsecurablePartitions(true)")

// policyRendered is a test hook called on every wanted-policy render.
//
//nolint:gochecknoglobals // test hook, nil in production
var policyRendered func()

// errProbeRollback ends the probe savepoint; it is never returned.
var errProbeRollback = errors.New("tenancy/postgres: probe rollback")

// wantedPolicyExprs renders the wanted policy on a temporary copy of the
// relation's columns, so the result compares exactly with pg_get_expr of
// the installed policy (see createProbeTable). It takes ACCESS SHARE on the
// relation only, which conflicts with no reader or writer.
func wantedPolicyExprs(db *gorm.DB, rel, expr string) (*policyExprs, error) {
	if policyRendered != nil {
		policyRendered()
	}
	var rendered []policyExprs
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf(createProbeTable, rel)).Error; err != nil {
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

// relationState is the state of one relation of an enrolled table's
// inheritance tree.
type relationState struct {
	State tableState `gorm:"embedded"`

	Name      string `gorm:"column:name"`
	Securable bool   `gorm:"column:securable"`
}

// applyTenancyPolicy brings an enrolled table and every relation that
// inherits from it to the wanted state. The whole tree is read, and the
// wanted policy rendered once for it, in one transaction on one connection
// without any conflicting lock; partitions share the parent's column types,
// so the rendering applies to each. Only relations that differ are changed.
func (p *Provider) applyTenancyPolicy(ctx context.Context, db *gorm.DB, m tenancy.ModelInfo) error {
	quote := func(s string) string {
		if p.adapter != nil {
			return p.adapter.QuoteIdentifier(s)
		}
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	quoted := quote(m.Table)
	expr := fmt.Sprintf(policyExpr, quote(m.TenantColumn), quote(m.PartitionColumn))

	var tree []relationState
	var want *policyExprs
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(treeStateSQL, quoted, quoted).Scan(&tree).Error; err != nil {
			return fmt.Errorf("read RLS state: %w", err)
		}
		if len(tree) == 0 {
			return fmt.Errorf("table %s not found", quoted)
		}
		for _, rel := range tree {
			if rel.Securable && rel.State.HasPolicy {
				want = renderWanted(ctx, tx, quoted, expr)
				break
			}
		}
		return nil
	}); err != nil {
		return err
	}

	for i, rel := range tree {
		if err := p.applyToRelation(ctx, db, rel, expr, want); err != nil {
			if i == 0 {
				return err
			}
			return fmt.Errorf("partition %s: %w", rel.Name, err)
		}
	}
	return nil
}

// applyToRelation checks one relation against the wanted state and, only
// when it differs, reconciles it under its own lock.
func (p *Provider) applyToRelation(
	ctx context.Context, db *gorm.DB, rel relationState, expr string, want *policyExprs,
) error {
	if !rel.Securable {
		return p.checkUnsecurable(ctx, rel.Name)
	}
	if err := p.checkOtherPermissive(ctx, rel.Name, rel.State); err != nil {
		return err
	}
	if (inspection{tableState: rel.State, want: want}).current() {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		return p.reconcile(ctx, tx, rel.Name, expr, want)
	})
}

// checkUnsecurable fails closed on a relation that cannot carry row-level
// security, unless WithAllowUnsecurablePartitions opted out.
func (p *Provider) checkUnsecurable(ctx context.Context, rel string) error {
	if !p.allowUnsecurablePartitions {
		return fmt.Errorf("%w: %s", ErrUnsecurablePartition, rel)
	}
	util.Log(ctx).WithField("partition", rel).
		Error("tenancy install: partition cannot carry row-level security; queries on it directly " +
			"are not isolated (allowed by WithAllowUnsecurablePartitions)")
	return nil
}

// checkOtherPermissive fails closed on permissive policies other than
// Frame's, unless WithAllowOtherPermissivePolicies opted out.
func (p *Provider) checkOtherPermissive(ctx context.Context, rel string, st tableState) error {
	if st.OtherPermissive == nil {
		return nil
	}
	if !p.allowOtherPermissive {
		return fmt.Errorf("%w: %s has %s", ErrPermissivePolicyConflict, rel, *st.OtherPermissive)
	}
	util.Log(ctx).WithField("table", rel).WithField("policies", *st.OtherPermissive).
		Error("tenancy install: other permissive policies are OR'd with the tenancy policy " +
			"and may void tenant isolation (allowed by WithAllowOtherPermissivePolicies)")
	return nil
}

// reconcile brings the relation to the wanted state under ACCESS EXCLUSIVE
// on that relation only, taken first so concurrent installs serialize and
// the state read under it is final. The policy is changed in place (ALTER
// POLICY) or, when an attribute ALTER POLICY cannot change differs, the
// replacement is created under a staging name before the old policy is
// dropped. Either way the transaction commits the new policy atomically:
// no session ever sees the relation without it.
func (p *Provider) reconcile(ctx context.Context, tx *gorm.DB, rel, expr string, want *policyExprs) error {
	if err := tx.Exec(fmt.Sprintf(lockTable, rel)).Error; err != nil {
		return err
	}
	in, err := inspect(ctx, tx, rel, expr, want)
	if err != nil {
		return err
	}
	if err = p.checkOtherPermissive(ctx, rel, in.tableState); err != nil {
		return err
	}
	var stmts []string
	if !in.RowSecurity {
		stmts = append(stmts, fmt.Sprintf(alterEnableRLS, rel))
	}
	if !in.ForceRowSecurity {
		stmts = append(stmts, fmt.Sprintf(alterForceRLS, rel))
	}
	if in.HasStaging {
		stmts = append(stmts, fmt.Sprintf("DROP POLICY %s ON %s", tenancyPolicyStaging, rel))
	}
	switch {
	case !in.HasPolicy:
		stmts = append(stmts, fmt.Sprintf(createPolicy, tenancyPolicyName, rel, expr, expr))
	case in.policyMatches():
	case in.PolicyCmd == "*" && in.PolicyPermissive:
		stmts = append(stmts, fmt.Sprintf(alterPolicy, rel, expr, expr))
	default:
		stmts = append(stmts,
			fmt.Sprintf(createPolicy, tenancyPolicyStaging, rel, expr, expr),
			fmt.Sprintf(dropPolicy, rel),
			fmt.Sprintf(renamePolicy, rel),
		)
	}
	for _, sql := range stmts {
		if execErr := tx.Exec(sql).Error; execErr != nil {
			return execErr
		}
	}
	return nil
}
