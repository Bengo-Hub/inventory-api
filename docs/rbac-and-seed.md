# RBAC and Seed (inventory-api)

**Last updated**: May 2026

## RBAC: DB-backed Permission/Role schema

inventory-api maintains its own RBAC tables following the same pattern as treasury-api. The system uses Ent ORM schemas under `internal/ent/schema/` and a DB-backed RBAC module at `internal/modules/rbac/`.

### Schemas

| Schema | Table | Description |
|--------|-------|-------------|
| `InventoryPermission` | `inventory_permissions` | Permission definitions (global, no tenant_id) |
| `InventoryRole` | `inventory_roles` | Role definitions (tenant-scoped) |
| `RolePermission` | `role_permissions` | Junction table: role <-> permission |
| `UserRoleAssignment` | `user_role_assignments` | User <-> role assignments (tenant-scoped) |
| `InventoryUser` | `inventory_users` | Local user reference (synced from auth-service) |
| `RateLimitConfig` | `rate_limit_configs` | Rate limiting configuration |
| `ServiceConfig` | `service_configs` | Service-level key-value configuration |

### Permission format

Permission codes follow the `inventory.{module}.{action}` pattern.

**Modules** (11):
- `items` -- catalog/SKU management
- `variants` -- item variant management
- `categories` -- item category management
- `warehouses` -- warehouse and location management
- `stock` -- stock adjustments, cycle counts, transfers
- `recipes` -- recipe/BOM management
- `consumptions` -- stock consumption tracking
- `reservations` -- inventory reservations and allocation
- `units` -- unit of measure management (**platform-only for manage operations** since units have no tenant_id)
- `config` -- service configuration management
- `users` -- user management

**Actions** (9):

| Action       | Description                          |
|-------------|--------------------------------------|
| `add`       | Create new records                   |
| `view`      | View any record                      |
| `view_own`  | View own/tenant-scoped records only  |
| `change`    | Update any record                    |
| `change_own`| Update own/tenant-scoped records only|
| `delete`    | Delete/cancel records                |
| `delete_own`| Delete own records only              |
| `manage`    | Full management (all of the above)   |
| `manage_own`| Full management of own scope only    |

Example permission codes: `inventory.items.view`, `inventory.stock.add`, `inventory.warehouses.change`, `inventory.units.manage`.

### Roles (seeded per tenant)

| Role Code | Description |
|-----------|-------------|
| `inventory_admin` | Full access to all inventory operations including config and user management |
| `warehouse_manager` | Manage warehouses, stock, reservations, recipes, and consumptions |
| `stock_clerk` | View and change stock, view items/warehouses, manage own consumptions |
| `viewer` | Read-only access to all inventory data |

### Role sync to the SSO (2026-12-03)

At every start, in the background, `internal/rolesync` pushes the roles a tenant admin can assign from Accounts (`warehouse_manager` and `stock_clerk`, scope `inventory`; `rbac.SSOCatalogue`) to `POST {AUTH_SERVICE_URL}/api/v1/s2s/roles/sync` with `X-API-Key: INTERNAL_SERVICE_KEY`, as one complete catalogue (`complete: true`). Each role carries the permission codes of its global role row as `cmd/seed` wrote them; if that read fails the role is pushed without them and a warning is logged. `inventory_admin` stays out (auth's `admin` maps to it), and so do `viewer` and `accountant`, which auth already holds under another scope.

Failures retry with exponential backoff and jitter: 6 attempts, 15 s per call, delays from 2 s capped at 2 minutes. A 408, 429, 5xx or network error is retried and any other 4xx is not. After the last attempt it logs an error and gives up until the next start; startup never waits. Auth records the permissions with the push and does not link them to its roles, so tokens are unchanged.

### API Endpoints

All RBAC endpoints are under `/{tenant}/` and require authentication:

| Method | Path | Description |
|--------|------|-------------|
| `GET`  | `/{tenant}/rbac/roles` | List roles for tenant |
| `GET`  | `/{tenant}/rbac/permissions` | List all permissions |
| `GET`  | `/{tenant}/rbac/assignments` | List role assignments |
| `POST` | `/{tenant}/rbac/assignments` | Assign role to user |
| `DELETE`| `/{tenant}/rbac/assignments/{id}` | Revoke role assignment |
| `GET`  | `/{tenant}/users/me/roles` | Get current user's roles |
| `GET`  | `/{tenant}/users/me/permissions` | Get current user's permissions |

## RBAC Bypass — strict RBAC (SEC-1)

The `RequirePermission` / `RequireAnyPermission` middleware grant full access (short-circuit the DB permission check) for:

| Subject | How |
|---------|-----|
| **Platform owner** (`claims.IsPlatformOwner` — the platform tenant, slug `codevertex`/`demo`) | Unconditional bypass. This is the **only** blanket bypass and is never gated by the flag below. |
| Local `inventory_admin` role | Real RBAC grant in `user_role_assignments`. A user holding this role bypasses per-route permission checks. |
| Any user holding the specific permission for the route | Normal RBAC. |

### Strict mode and tenant superusers/admins

Historically a tenant **superuser/admin** (`claims.IsSuperuser()` / `claims.IsAdmin()`, which is *not* `IsPlatformOwner`) was auto-permitted on every guarded endpoint **just for carrying the global role**, with no explicit inventory role — a silent bypass (SEC-1).

Under **strict RBAC (the default)** that silent bypass is removed. Such users now go through real RBAC. To avoid any lockout, the same middleware **JIT-provisions** them first: `EnsureUserFromToken` → `assignDefaultRoleFromJWT` maps `superuser`/`admin`/`tenant_admin`/`owner` → an explicit `inventory_admin` role grant, and the immediately-following `HasRole(inventory_admin)` check then permits the request. The migration is therefore automatic and happens within the very request that previously bypassed — **zero lockout window**, and access becomes auditable real RBAC instead of an invisible bypass.

### Escape hatch — `INVENTORY_STRICT_RBAC`

| Value | Effect |
|-------|--------|
| unset / empty / `true` / `1` (default) | **Strict** — tenant superusers/admins must hold a real inventory role (granted by JIT). Only platform owners bypass. |
| `false` / `0` / `off` / `no` | **Legacy** — restores the blanket superuser/admin bypass. Use only if a live user is ever locked out. |

The flag is read once at `rbac.NewService` construction. Platform-owner bypass is **not** affected by the flag.

---

## Seed

Run `go run ./cmd/seed` to seed:

1. **Units** (global, no tenant_id)
2. **Warehouses, categories, items, balances** (tenant-scoped for urban-loft + codevertex-demo)
3. **Suppliers** — `codevertex-demo` gets "Demo Distributor Co." (MPESA, 30-day terms) via `seedSuppliers()`
4. **Reorder config** — 3 items (BEV-ESP-001, BEV-CAP-001, BEV-LAT-001) on `codevertex-demo` get `auto_reorder_enabled=true`, `preferred_supplier_id=<demo-supplier>`, `reorder_level=10`, `reorder_quantity=50` via `seedReorderConfig()`
5. **Permissions** (99 permissions: 11 modules x 9 actions)
6. **Roles** (4 system roles per tenant)
7. **Role-permission assignments** (admin gets all, others get subsets)
8. **Rate limit configs** (global, per-tenant, per-IP, per-user, per-endpoint)
9. **Service configs** (platform-level defaults)

### Important: `units` module

The `unit` entity has **no tenant_id** -- it is global/shared across all tenants. Only platform owners should have `inventory.units.manage` permission. The `warehouse_manager` and `stock_clerk` roles only get `inventory.units.view`.

## Module structure

```
internal/modules/rbac/
  models.go          -- InventoryUser, InventoryRole, InventoryPermission, UserRoleAssignment
  repository.go      -- Repository interface + filter types
  repository_ent.go  -- Ent-backed implementation
  service.go         -- Business logic (HasPermission, AssignRole, SyncUser, etc.)
```

## References

- Treasury-api reference: `finance-service/treasury-api/internal/modules/rbac/` (same pattern)
- Auth-api seed: `auth-service/auth-api/cmd/seed`
- Ordering-backend tenant sync: `ordering-service/ordering-backend/cmd/seed`
- inventory-ui: Sidebar and route visibility use permission codes like `inventory.items.view`
