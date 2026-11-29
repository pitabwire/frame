package postgres

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/pitabwire/frame/v3/tenancy"
)

// ArmingCheck verifies the database role used for application queries
// does not bypass RLS (not superuser, not BYPASSRLS). Intended for
// readiness (/readyz), never liveness.
//
// Construct with a function that returns a *gorm.DB for the app pool
// (not the migration superuser pool).
type ArmingCheck struct {
	// DB returns a session for the app role. Called on each CheckHealth.
	DB func(ctx context.Context) *gorm.DB
	// NameOverride optional checker name (default tenancy_provider_armed).
	NameOverride string
}

// Name implements frame.NamedChecker when used with AddHealthCheck.
func (c *ArmingCheck) Name() string {
	if c.NameOverride != "" {
		return c.NameOverride
	}
	return "tenancy_provider_armed"
}

// CheckHealth reports an error if the current DB role can bypass RLS.
func (c *ArmingCheck) CheckHealth() error {
	if c == nil || c.DB == nil {
		return errors.New("tenancy arming: no database accessor")
	}
	ctx := tenancy.WithProbeScope(context.Background(), "tenancy arming check")
	db := c.DB(ctx)
	if db == nil {
		return errors.New("tenancy arming: no database session")
	}
	var flags struct {
		Super  bool
		Bypass bool
	}
	res := db.WithContext(ctx).Raw(`
		SELECT COALESCE(rolsuper, false) AS super, COALESCE(rolbypassrls, false) AS bypass
		FROM pg_roles WHERE rolname = current_user`).Scan(&flags)
	if res.Error != nil {
		return fmt.Errorf("tenancy arming: query role flags: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return errors.New("tenancy arming: current_user not found in pg_roles")
	}
	super, bypass := flags.Super, flags.Bypass
	if super {
		return errors.New("tenancy arming: current_user is superuser (bypasses RLS)")
	}
	if bypass {
		return errors.New("tenancy arming: current_user has BYPASSRLS")
	}
	return nil
}
