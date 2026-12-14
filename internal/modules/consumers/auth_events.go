package consumers

import (
	"context"
	"fmt"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	entinvuser "github.com/bengobox/inventory-service/internal/ent/inventoryuser"
	enttenant "github.com/bengobox/inventory-service/internal/ent/tenant"
	entuseroutlet "github.com/bengobox/inventory-service/internal/ent/useroutlet"
	"github.com/bengobox/inventory-service/internal/ent/userroleassignment"
	entwarehouse "github.com/bengobox/inventory-service/internal/ent/warehouse"
	"github.com/bengobox/inventory-service/internal/modules/rbac"
)

const authEventsStream = "auth"

// AuthEventsConsumer consumes auth-service user events for proactive user sync.
//
// Besides syncing the InventoryUser/RBAC shadow, it projects each user's outlet
// assignments (carried on the auth.user event) into the local UserOutlet table.
// UserOutlet is what /inventory/my-outlets uses to scope non-HQ users to the
// outlets they may log in to — it is the inventory-side mirror of the outlet
// memberships owned by auth-service.
type AuthEventsConsumer struct {
	log     *zap.Logger
	rbacSvc *rbac.Service
	orm     *ent.Client
	cache   *sharedcache.Aside
	// posPin reads a member's till PIN (SetPOSPinLookup).
	posPin POSPinLookup
}

func NewAuthEventsConsumer(log *zap.Logger, rbacSvc *rbac.Service, orm *ent.Client, cache *sharedcache.Aside) *AuthEventsConsumer {
	return &AuthEventsConsumer{
		log:     log.Named("consumers.auth_events"),
		rbacSvc: rbacSvc,
		orm:     orm,
		cache:   cache,
	}
}

// Start subscribes to auth.user.* via JetStream durable consumers.
func (c *AuthEventsConsumer) Start(ctx context.Context, nc *nats.Conn) error {
	if nc == nil {
		c.log.Warn("NATS not available, skipping auth user event subscriptions")
		return nil
	}

	js, err := nc.JetStream()
	if err != nil {
		return fmt.Errorf("auth events: jetstream init: %w", err)
	}

	// Ensure auth stream exists (guard against startup race with auth-api).
	if _, err := js.StreamInfo(authEventsStream); err != nil {
		if _, addErr := js.AddStream(&nats.StreamConfig{
			Name:      authEventsStream,
			Subjects:  []string{"auth.>"},
			Retention: nats.LimitsPolicy,
			MaxAge:    72 * time.Hour,
			Storage:   nats.FileStorage,
		}); addErr != nil && addErr != nats.ErrStreamNameAlreadyInUse {
			c.log.Warn("auth events: ensure auth stream failed", zap.Error(addErr))
		}
	}

	type sub struct {
		subject string
		durable string
		handler func(context.Context, *sharedevents.Event) error
	}
	subs := []sub{
		{"auth.user.created", "inv-auth-user-created", c.handleUserCreated},
		{"auth.user.updated", "inv-auth-user-updated", c.handleUserUpdated},
		// Terminal/PIN provisioning: store the bcrypt PIN hash so /inventory/auth/pin/* works.
		{"auth.user.pin_set", "inv-auth-user-pin-set", c.handlePinSet},
		// Branding cache invalidation: tenant edits in auth must drop the cached tenant:{slug}
		// entry, otherwise document generation keeps serving stale company name/address/KRA PIN
		// for up to the 6h TTL.
		{"auth.tenant.updated", "inv-auth-tenant-updated", c.handleTenantChanged},
		{"auth.tenant.created", "inv-auth-tenant-created", c.handleTenantChanged},
		{"auth.user.deleted", "inv-auth-user-deleted", c.handleUserDeleted},
		// Saved signature replaced or deleted: drop the cached lookup so a document that falls
		// back to the current signature (an approval without a fixed copy) shows the new one.
		{authclient.EventUserSignatureUpdated, "inv-auth-user-signature-updated", c.handleSignatureUpdated},
	}

	for _, s := range subs {
		s := s
		sharedevents.SubscribeQueueWithRebind(c.log, js, "auth", s.subject, s.durable, func(msg *nats.Msg) {
			evt, err := sharedevents.FromJSON(msg.Data)
			if err != nil {
				c.log.Error("failed to unmarshal auth user event",
					zap.String("subject", s.subject), zap.Error(err))
				_ = msg.Nak()
				return
			}
			if err := s.handler(context.Background(), evt); err != nil {
				c.log.Error("failed to handle auth user event",
					zap.String("subject", s.subject), zap.Error(err))
				_ = msg.Nak()
				return
			}
			_ = msg.Ack()
		},
			nats.Durable(s.durable),
			nats.AckExplicit(),
			nats.AckWait(30*time.Second),
			nats.MaxDeliver(5),
			nats.DeliverAll(),
		)
	}

	c.log.Info("auth event subscriptions active",
		zap.String("subjects", "auth.user.created, auth.user.updated, auth.tenant.created, auth.tenant.updated"))
	return nil
}

// inventoryServiceRoles are role names only inventory uses; generic names (manager, cashier,
// staff) prove nothing in a tenant that runs several products.
var inventoryServiceRoles = map[string]bool{
	"inventory_admin": true, "warehouse_manager": true, "stock_clerk": true, "storekeeper": true,
	"store_manager": true, "storemanager": true,
}

// relevant reports whether an auth.user event concerns inventory (shared UserRelevance): admin
// roles, an outlet inventory mirrors as a warehouse, or an inventory-only role. Users already
// provisioned here keep receiving updates, so nothing that works today is dropped.
func (c *AuthEventsConsumer) relevant(ctx context.Context, evt *sharedevents.Event, userID uuid.UUID) bool {
	if c.orm == nil {
		return true
	}
	if exists, err := c.orm.InventoryUser.Query().
		Where(entinvuser.TenantID(evt.TenantID), entinvuser.AuthServiceUserID(userID)).Exist(ctx); err == nil && exists {
		return true
	}
	return c.relevance().Relevant(ctx, evt.TenantID, evt.Payload)
}

// relevance is inventory's reading of an auth.user event: auth-api's services list when the
// event has one, else the role and outlet rules.
func (c *AuthEventsConsumer) relevance() sharedevents.UserRelevance {
	return sharedevents.UserRelevance{
		Service:      rbac.ServiceTag,
		ServiceRoles: inventoryServiceRoles,
		OutletKnown: func(ctx context.Context, tenantID, outletID uuid.UUID) bool {
			ok, err := c.orm.Warehouse.Query().Where(entwarehouse.TenantID(tenantID), entwarehouse.OutletID(outletID)).Exist(ctx)
			return err == nil && ok
		},
	}
}

// revoked removes this tenant's local copy of the user when auth-api says the member is not
// meant to use inventory (the event's services list leaves inventory out). Reports whether the
// event was handled that way.
func (c *AuthEventsConsumer) revoked(ctx context.Context, evt *sharedevents.Event, userID uuid.UUID) (bool, error) {
	if !c.relevance().Revoked(evt.Payload) {
		return false, nil
	}
	tenantID := evt.TenantID
	if err := c.removeLocalUser(ctx, &tenantID, userID); err != nil {
		return true, fmt.Errorf("remove user outside inventory: %w", err)
	}
	return true, nil
}

func (c *AuthEventsConsumer) handleUserCreated(ctx context.Context, evt *sharedevents.Event) error {
	userIDStr, _ := evt.Payload["user_id"].(string)
	email, _ := evt.Payload["email"].(string)
	name, _ := evt.Payload["full_name"].(string)

	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", userIDStr, err)
	}
	if evt.TenantID == uuid.Nil {
		return fmt.Errorf("missing tenant_id in auth.user.created event")
	}
	if handled, err := c.revoked(ctx, evt, userID); handled {
		return err
	}
	if !c.relevant(ctx, evt, userID) {
		c.log.Debug("skipping user outside inventory", zap.String("user_id", userID.String()))
		return nil
	}

	if _, err := c.rbacSvc.SyncUser(ctx, evt.TenantID, userID, email, name); err != nil {
		return fmt.Errorf("sync user from auth.user.created: %w", err)
	}
	c.adoptPOSPin(ctx, evt.TenantID, userID)

	// Persist the user's service-level inventory role from the global roles carried on the
	// event, so RBAC (and PIN terminal sessions, which have no SSO JWT to read roles from)
	// resolve the right permissions without waiting for a first SSO request to JIT-provision.
	c.syncServiceRoles(ctx, evt.TenantID, userID, email, evt.Payload)

	if err := c.reconcileUserOutlets(ctx, evt.TenantID, userID, evt.Payload); err != nil {
		return fmt.Errorf("reconcile outlets from auth.user.created: %w", err)
	}

	c.log.Info("user synced from auth.user.created",
		zap.String("user_id", userID.String()),
		zap.String("tenant_id", evt.TenantID.String()))
	return nil
}

func (c *AuthEventsConsumer) handleUserUpdated(ctx context.Context, evt *sharedevents.Event) error {
	userIDStr, _ := evt.Payload["user_id"].(string)
	email, _ := evt.Payload["email"].(string)
	name, _ := evt.Payload["full_name"].(string)

	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", userIDStr, err)
	}
	if evt.TenantID == uuid.Nil {
		return fmt.Errorf("missing tenant_id in auth.user.updated event")
	}
	if handled, err := c.revoked(ctx, evt, userID); handled {
		return err
	}
	if !c.relevant(ctx, evt, userID) {
		c.log.Debug("skipping user outside inventory", zap.String("user_id", userID.String()))
		return nil
	}

	if _, err := c.rbacSvc.SyncUser(ctx, evt.TenantID, userID, email, name); err != nil {
		return fmt.Errorf("sync user from auth.user.updated: %w", err)
	}
	c.adoptPOSPin(ctx, evt.TenantID, userID)

	// Re-sync the service role so a role change in auth (e.g. cashier → manager) propagates.
	c.syncServiceRoles(ctx, evt.TenantID, userID, email, evt.Payload)

	if err := c.reconcileUserOutlets(ctx, evt.TenantID, userID, evt.Payload); err != nil {
		return fmt.Errorf("reconcile outlets from auth.user.updated: %w", err)
	}

	c.log.Info("user synced from auth.user.updated",
		zap.String("user_id", userID.String()),
		zap.String("tenant_id", evt.TenantID.String()))
	return nil
}

// handlePinSet stores the bcrypt PIN hash carried on an auth.user.pin_set event so the user
// can authenticate at an inventory terminal. Only acts on events for service "inventory".
func (c *AuthEventsConsumer) handlePinSet(ctx context.Context, evt *sharedevents.Event) error {
	service, _ := evt.Payload["service"].(string)
	userIDStr, _ := evt.Payload["user_id"].(string)
	pinHash, _ := evt.Payload["pin_hash"].(string)
	if service == "pos" {
		// One PIN per person across the till and inventory.
		id, err := uuid.Parse(userIDStr)
		if err != nil {
			return fmt.Errorf("invalid user_id %q in pin_set: %w", userIDStr, err)
		}
		return c.followPOSPinChange(ctx, evt.TenantID, id, pinHash)
	}
	if service != "" && service != "inventory" {
		return nil // PIN provisioned for a different service (library/…)
	}
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		return fmt.Errorf("invalid user_id %q in pin_set: %w", userIDStr, err)
	}
	if evt.TenantID == uuid.Nil || pinHash == "" {
		return fmt.Errorf("missing tenant_id or pin_hash in pin_set event")
	}
	if handled, err := c.revoked(ctx, evt, userID); handled {
		return err
	}

	// Ensure the local user exists first (pin_set may arrive before user.created is processed).
	email, _ := evt.Payload["email"].(string)
	name, _ := evt.Payload["full_name"].(string)
	if _, serr := c.rbacSvc.SyncUser(ctx, evt.TenantID, userID, email, name); serr != nil {
		return fmt.Errorf("sync user for pin_set: %w", serr)
	}

	n, uerr := c.orm.InventoryUser.Update().
		Where(entinvuser.TenantID(evt.TenantID), entinvuser.AuthServiceUserID(userID)).
		SetPinHash(pinHash).
		SetPinFailedAttempts(0).
		ClearPinLockedUntil().
		Save(ctx)
	if uerr != nil {
		return fmt.Errorf("store pin hash: %w", uerr)
	}
	c.log.Info("stored terminal PIN hash", zap.String("user_id", userID.String()),
		zap.String("tenant_id", evt.TenantID.String()), zap.Int("updated", n))

	// The pin_set event carries the user's global roles — persist the mapped inventory role
	// now so the very first PIN login resolves the correct permissions (PIN sessions have no
	// SSO JWT to derive roles from; without this a PIN user logs in with zero permissions).
	c.syncServiceRoles(ctx, evt.TenantID, userID, email, evt.Payload)
	return nil
}

// handleUserDeleted hard-deletes this user's local inventory-api rows after auth-api
// permanently deletes the account (AdminPurgeUser).
func (c *AuthEventsConsumer) handleUserDeleted(ctx context.Context, evt *sharedevents.Event) error {
	userIDStr, _ := evt.Payload["user_id"].(string)
	authServiceUserID, err := uuid.Parse(userIDStr)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", userIDStr, err)
	}
	if err := c.removeLocalUser(ctx, nil, authServiceUserID); err != nil {
		return err
	}
	c.log.Info("user hard-deleted from auth.user.deleted event", zap.String("user_id", userIDStr))
	return nil
}

// removeLocalUser hard-deletes the local copy of a user: in one tenant (tenantID set: the member
// is not meant to use inventory there) or wherever it is (nil: the account was deleted).
// user_role_assignments has a real OnDelete:NoAction FK to inventory_users, so it goes first;
// user_outlets has no DB FK (app level only) but goes too. Records that point at the user (stock
// movements, approvals) keep their user id, as with account deletion. Nothing to remove is fine.
func (c *AuthEventsConsumer) removeLocalUser(ctx context.Context, tenantID *uuid.UUID, authServiceUserID uuid.UUID) error {
	tx, err := c.orm.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start tx: %w", err)
	}
	q := tx.InventoryUser.Query().Where(entinvuser.AuthServiceUserID(authServiceUserID))
	outlets := tx.UserOutlet.Delete().Where(entuseroutlet.UserID(authServiceUserID))
	if tenantID != nil {
		q = q.Where(entinvuser.TenantID(*tenantID))
		outlets = outlets.Where(entuseroutlet.TenantID(*tenantID))
	}
	invUsers, err := q.All(ctx)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("query inventory user: %w", err)
	}
	if len(invUsers) == 0 {
		_ = tx.Rollback()
		return nil // never synced locally: nothing to clean up
	}
	ids := make([]uuid.UUID, len(invUsers))
	for i, u := range invUsers {
		ids[i] = u.ID
	}
	if _, err := tx.UserRoleAssignment.Delete().Where(userroleassignment.UserIDIn(ids...)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("delete user role assignments: %w", err)
	}
	if _, err := outlets.Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("delete user outlets: %w", err)
	}
	if _, err := tx.InventoryUser.Delete().Where(entinvuser.IDIn(ids...)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("delete inventory user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	c.log.Info("local user removed", zap.String("user_id", authServiceUserID.String()), zap.Bool("one_tenant", tenantID != nil))
	return nil
}

// syncServiceRoles maps the global roles carried on an auth.user event to an inventory
// service role and assigns it locally (idempotent). No-op when the event carries no roles,
// so a profile-only update never downgrades a user to the default viewer role.
func (c *AuthEventsConsumer) syncServiceRoles(ctx context.Context, tenantID, authUserID uuid.UUID, email string, payload map[string]any) {
	roles := stringSliceFromPayload(payload["roles"])
	if len(roles) == 0 {
		return
	}
	slug, _ := payload["tenant_slug"].(string)
	if _, err := c.rbacSvc.EnsureUserFromToken(ctx, tenantID, authUserID, email, slug, roles...); err != nil {
		c.log.Warn("sync service roles failed",
			zap.String("user_id", authUserID.String()),
			zap.String("tenant_id", tenantID.String()),
			zap.Strings("roles", roles),
			zap.Error(err))
	}
}

// stringSliceFromPayload coerces a JSON array payload value (decoded as []any of strings,
// or already []string) into []string, dropping non-string / empty entries.
func stringSliceFromPayload(v any) []string {
	switch t := v.(type) {
	case []string:
		out := make([]string, 0, len(t))
		for _, s := range t {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// handleTenantChanged invalidates the cached tenant branding (tenant:{slug}) when a tenant's
// profile changes in auth, so generated documents pick up the new company name / address / KRA PIN
// immediately instead of serving the 6h-TTL cached copy.
//
// A rename in auth keeps the UUID and changes the slug, so the local tenants row moves onto the
// new slug here (auth owns both) and the cache entry under the old slug is dropped as well.
func (c *AuthEventsConsumer) handleTenantChanged(ctx context.Context, evt *sharedevents.Event) error {
	slug, _ := evt.Payload["slug"].(string)
	if slug == "" {
		return nil
	}
	tenantID := evt.TenantID
	if tenantID == uuid.Nil {
		if v, ok := evt.Payload["tenant_id"].(string); ok {
			tenantID, _ = uuid.Parse(v)
		}
	}
	oldSlug := c.syncLocalTenantSlug(ctx, tenantID, slug)
	if c.cache == nil {
		return nil
	}
	for _, s := range []string{slug, oldSlug} {
		if s != "" {
			c.cache.Invalidate(ctx, sharedcache.TenantCacheKey(s))
			c.log.Info("invalidated tenant branding cache on auth.tenant change", zap.String("slug", s))
		}
	}
	return nil
}

// syncLocalTenantSlug writes newSlug onto the local tenant row and returns the slug it carried
// before when that differed (empty otherwise). The row is left alone when it is not synced yet or
// when another local row already holds newSlug (unique index).
func (c *AuthEventsConsumer) syncLocalTenantSlug(ctx context.Context, tenantID uuid.UUID, newSlug string) string {
	if c.orm == nil || tenantID == uuid.Nil {
		return ""
	}
	row, err := c.orm.Tenant.Get(ctx, tenantID)
	if err != nil || row.Slug == newSlug {
		return ""
	}
	clash, err := c.orm.Tenant.Query().Where(enttenant.SlugEQ(newSlug), enttenant.IDNEQ(tenantID)).Exist(ctx)
	if err != nil || clash {
		c.log.Warn("tenant slug rename not projected: new slug held by another local row",
			zap.String("tenant_id", tenantID.String()), zap.String("old_slug", row.Slug),
			zap.String("new_slug", newSlug), zap.Error(err))
		return row.Slug
	}
	if err := c.orm.Tenant.UpdateOneID(tenantID).SetSlug(newSlug).Exec(ctx); err != nil {
		c.log.Warn("tenant slug rename not projected", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return row.Slug
	}
	c.log.Info("tenant slug renamed from auth", zap.String("tenant_id", tenantID.String()),
		zap.String("old_slug", row.Slug), zap.String("new_slug", newSlug))
	return row.Slug
}

// reconcileUserOutlets makes the user's UserOutlet rows match the outlet set carried
// on the auth.user event, for the given tenant. The home outlet is the first entry.
//
// Idempotent and safe against partial events: when the payload carries NO outlet
// information at all (e.g. a profile-only or pin_set update), assignments are left
// untouched. An explicit empty assignment (outlet_id:"") clears them.
func (c *AuthEventsConsumer) reconcileUserOutlets(ctx context.Context, tenantID, userID uuid.UUID, payload map[string]any) error {
	if c.orm == nil {
		return nil
	}
	desired, present := desiredOutletSet(payload)
	if !present {
		return nil // event carries no outlet assignment info — don't touch existing rows
	}

	existing, err := c.orm.UserOutlet.Query().
		Where(entuseroutlet.TenantID(tenantID), entuseroutlet.UserID(userID)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("load user outlets: %w", err)
	}
	existingByOutlet := make(map[uuid.UUID]*ent.UserOutlet, len(existing))
	for _, a := range existing {
		existingByOutlet[a.OutletID] = a
	}
	desiredSet := make(map[uuid.UUID]bool, len(desired))
	for _, o := range desired {
		desiredSet[o] = true
	}

	// Remove assignments that are no longer desired.
	for outletID, row := range existingByOutlet {
		if !desiredSet[outletID] {
			if delErr := c.orm.UserOutlet.DeleteOne(row).Exec(ctx); delErr != nil && !ent.IsNotFound(delErr) {
				return fmt.Errorf("remove stale user outlet: %w", delErr)
			}
		}
	}

	// Insert missing assignments. The first outlet in the list is the home outlet.
	for i, outletID := range desired {
		if _, ok := existingByOutlet[outletID]; ok {
			continue
		}
		if _, createErr := c.orm.UserOutlet.Create().
			SetTenantID(tenantID).
			SetUserID(userID).
			SetOutletID(outletID).
			SetIsHomeOutlet(i == 0).
			Save(ctx); createErr != nil && !ent.IsConstraintError(createErr) {
			return fmt.Errorf("assign user outlet: %w", createErr)
		}
	}

	c.log.Info("user-outlet assignments reconciled",
		zap.String("user_id", userID.String()),
		zap.String("tenant_id", tenantID.String()),
		zap.Int("outlets", len(desired)))
	return nil
}

// desiredOutletSet extracts the desired outlet assignment set from an auth.user
// event payload. Returns (set, true) when the payload carries assignment info —
// either outlet_ids (array, used by the seed/multi-outlet path) or outlet_id
// (single, used by the admin member-management path; "" means clear). Returns
// (nil, false) when no outlet key is present, signalling "leave assignments as-is".
func desiredOutletSet(payload map[string]any) ([]uuid.UUID, bool) {
	if raw, ok := payload["outlet_ids"]; ok {
		arr, _ := raw.([]any)
		out := make([]uuid.UUID, 0, len(arr))
		for _, v := range arr {
			if s, ok := v.(string); ok {
				if id, err := uuid.Parse(s); err == nil {
					out = append(out, id)
				}
			}
		}
		return out, true
	}
	if raw, ok := payload["outlet_id"]; ok {
		s, _ := raw.(string)
		if s == "" {
			return nil, true // explicit clear
		}
		if id, err := uuid.Parse(s); err == nil {
			return []uuid.UUID{id}, true
		}
		return nil, true
	}
	return nil, false
}
