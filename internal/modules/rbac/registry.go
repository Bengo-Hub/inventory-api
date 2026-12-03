package rbac

import (
	"context"

	"github.com/bengobox/inventory-service/internal/rolesync"
)

// registryRole is one role in the catalogue pushed to auth-api's role registry.
type registryRole struct {
	RoleCode    string
	Name        string
	Description string
}

// assignableRoles are the inventory roles a tenant admin can give from Accounts. inventory_admin is
// left out: the admin role already maps to it. viewer and accountant are in the catalogue already,
// scoped to pos, and a push here would move them.
var assignableRoles = []registryRole{
	{RoleCode: RoleWarehouseManager, Name: "Warehouse Manager", Description: "Purchases, goods received, items, stock and stock counts."},
	{RoleCode: RoleStockClerk, Name: "Stock Clerk", Description: "Stock movements and counts. Can view purchases but not raise them."},
}

// PermissionsOf returns the permission codes of a global role; SSOCatalogue uses it to record each
// role's permissions with the push.
type PermissionsOf func(ctx context.Context, roleCode string) ([]string, error)

// SSOCatalogue is the catalogue pushed to auth-api's POST /api/v1/s2s/roles/sync
// (internal/rolesync), scope inventory: the assignable roles, each with the permission codes of its
// global role as cmd/seed wrote them. Auth only records the permissions. A failed read keeps the
// role and leaves its permissions out (reported through onErr), so the push itself is never lost.
func SSOCatalogue(ctx context.Context, perms PermissionsOf, onErr func(roleCode string, err error)) []rolesync.Role {
	out := make([]rolesync.Role, 0, len(assignableRoles))
	for _, r := range assignableRoles {
		role := rolesync.Role{Code: r.RoleCode, Name: r.Name, Description: r.Description, Scope: ServiceTag}
		if perms != nil {
			codes, err := perms(ctx, r.RoleCode)
			if err != nil {
				if onErr != nil {
					onErr(r.RoleCode, err)
				}
			} else {
				role.Permissions = codes
			}
		}
		out = append(out, role)
	}
	return out
}
