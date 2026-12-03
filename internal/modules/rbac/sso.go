package rbac

import (
	"context"
	"fmt"

	"github.com/bengobox/logistics-service/internal/ent"
	"github.com/bengobox/logistics-service/internal/ent/logisticspermission"
	"github.com/bengobox/logistics-service/internal/ent/userroleassignment"
	"github.com/bengobox/logistics-service/internal/rolesync"
)

// SSO role codes: what the logistics system roles are called in auth-api, where a role code is
// global across every service. admin is auth's own tenant admin role, so the logistics
// administrator is logistics_admin; dispatcher and driver keep their codes (driver is already a
// logistics role in auth's seed). SystemRoleForSSO maps each back.
const (
	SSORoleAdmin      = "logistics_admin"
	SSORoleDispatcher = RoleDispatcher
	SSORoleDriver     = RoleDriver
)

var ssoCodes = map[string]struct{ code, name string }{
	RoleAdmin:      {SSORoleAdmin, "Logistics administrator"},
	RoleDispatcher: {SSORoleDispatcher, "Logistics dispatcher"},
	RoleDriver:     {SSORoleDriver, "Driver"},
}

// SSOCatalogue is the role catalogue pushed to auth-api (internal/rolesync): every system role under
// its SSO code, scope logistics, with its permission codes (the administrator's are every code in
// the catalogue, read from the database). None is customer-facing. Logistics has no role editing
// API, so the system roles change only with a deploy and the startup sync keeps auth current.
func SSOCatalogue(ctx context.Context, client *ent.Client) ([]rolesync.Role, error) {
	all, err := client.LogisticsPermission.Query().Select(logisticspermission.FieldPermissionCode).Strings(ctx)
	if err != nil {
		return nil, fmt.Errorf("rbac: list permissions: %w", err)
	}
	return ssoCatalogue(all), nil
}

func ssoCatalogue(allPermissions []string) []rolesync.Role {
	roles := SystemRoles()
	out := make([]rolesync.Role, 0, len(roles))
	for _, r := range roles {
		sso := ssoCodes[r.Code]
		perms := r.Permissions
		if perms == nil {
			perms = allPermissions
		}
		out = append(out, rolesync.Role{
			Code: sso.code, Name: sso.name, Description: r.Description, Scope: "logistics",
			Permissions: append([]string(nil), perms...),
		})
	}
	return out
}

// UnusedRoles is a read-only clean-up report: custom (non-system) roles nobody holds in any tenant
// (no assignment that has not ended). Logistics roles are platform-wide, so a role is only unused
// when no tenant uses it. System roles are seeded and never listed; nothing is deleted.
func UnusedRoles(ctx context.Context, client *ent.Client) ([]RoleView, error) {
	roles, err := client.LogisticsRole.Query().
		WithPermissions(func(q *ent.LogisticsPermissionQuery) { q.Select(logisticspermission.FieldPermissionCode) }).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("rbac: list roles: %w", err)
	}
	var counts []struct {
		RoleID string `json:"role_id"`
		Count  int    `json:"count"`
	}
	if err := client.UserRoleAssignment.Query().
		Where(userroleassignment.Or(userroleassignment.ExpiresAtIsNil(), userroleassignment.ExpiresAtGT(nowFunc()))).
		GroupBy(userroleassignment.FieldRoleID).Aggregate(ent.Count()).Scan(ctx, &counts); err != nil {
		return nil, fmt.Errorf("rbac: count assignments: %w", err)
	}
	held := make(map[string]bool, len(counts))
	for _, c := range counts {
		held[c.RoleID] = c.Count > 0
	}
	out := []RoleView{}
	for _, r := range roles {
		if r.IsSystemRole || held[r.ID.String()] {
			continue
		}
		codes := make([]string, 0, len(r.Edges.Permissions))
		for _, p := range r.Edges.Permissions {
			codes = append(codes, p.PermissionCode)
		}
		out = append(out, RoleView{ID: r.ID, RoleCode: r.RoleCode, Name: r.Name, Description: r.Description,
			Permissions: codes})
	}
	return out, nil
}
