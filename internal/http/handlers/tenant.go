package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/modules/tenant"
)

// tenantSyncerInstance resolves slugs to UUIDs by syncing from auth-api if not cached locally.
var tenantSyncerInstance *tenant.Syncer

// SetTenantDB is kept for backward compatibility but now a no-op.
func SetTenantDB(_ interface{}) {}

// SetTenantSyncer sets the tenant syncer for slug-to-UUID resolution via auth-api.
func SetTenantSyncer(syncer *tenant.Syncer) {
	tenantSyncerInstance = syncer
}

// ResolveTenantForRequest resolves the target tenant UUID from the request,
// following the platform-owner override pattern:
//
//  1. Platform owners: check ?tenantId= query param (allows cross-tenant access)
//  2. httpware context (set by TenantV2 middleware from headers/JWT/URL)
//  3. URL path param {tenant}
//  4. JWT claims fallback
//
// Returns (uuid.Nil, true) when the caller is a platform owner and no specific
// tenant was requested — the handler should return data for ALL tenants.
// Returns (uuid.Nil, false) when tenant resolution fails entirely.
func ResolveTenantForRequest(r *http.Request) (uuid.UUID, bool) {
	ctx := r.Context()
	// TenantV2 runs before authentication on the /{tenant} routes, so it never sees the token and
	// never marks a platform owner; read the flag from the claims as well. Without this a platform
	// owner's ?tenantId= and slug URL were ignored and the call fell back to the owner's own
	// tenant (a recipe recost for urban-loft recosted 0 recipes, 2026-12-02).
	claims, haveClaims := authclient.ClaimsFromContext(ctx)
	isPO := httpware.IsPlatformOwner(ctx) || (haveClaims && claims.IsPlatformOwner)

	// 1. Platform owner query-param override
	if isPO {
		if q := r.URL.Query().Get("tenantId"); q != "" {
			if id, err := uuid.Parse(q); err == nil {
				return id, true
			}
		}
	}

	// 2. httpware context (from TenantV2 middleware)
	if tenantIDStr := httpware.GetTenantID(ctx); tenantIDStr != "" {
		if id, err := uuid.Parse(tenantIDStr); err == nil {
			if isPO && haveClaims && claims.TenantID == tenantIDStr {
				return uuid.Nil, true // platform owner's own tenant → all
			}
			return id, true
		}
	}

	// 3. URL path parameter {tenant}: a UUID, or for a platform owner a slug naming another
	// tenant (another user's slug is their own tenant, which step 4 already gives).
	if param := chi.URLParam(r, "tenant"); param != "" {
		if id, err := uuid.Parse(param); err == nil {
			return id, true
		}
		if isPO && haveClaims && !strings.EqualFold(param, claims.GetTenantSlug()) && tenantSyncerInstance != nil {
			if id, err := tenantSyncerInstance.SyncTenant(ctx, param); err == nil && id != uuid.Nil {
				return id, true
			}
		}
	}

	// 4. JWT claims fallback
	if haveClaims && claims.TenantID != "" {
		if id, err := uuid.Parse(claims.TenantID); err == nil {
			if isPO {
				return uuid.Nil, true
			}
			return id, true
		}
	}

	if isPO {
		return uuid.Nil, true
	}
	return uuid.Nil, false
}

// parseTenantID resolves tenant UUID using the shared platform-owner-aware resolver.
// Falls back to slug-to-UUID lookup via the tenant table for unauthenticated requests.
func parseTenantID(r *http.Request) (uuid.UUID, error) {
	id, ok := ResolveTenantForRequest(r)
	if ok && id != uuid.Nil {
		return id, nil
	}

	// Fallback: resolve slug from URL or context to UUID via tenant table
	slug := httpware.GetTenantSlug(r.Context())
	if slug == "" {
		// Try URL path param as slug
		if param := chi.URLParam(r, "tenant"); param != "" {
			if _, err := uuid.Parse(param); err != nil {
				slug = param // Not a UUID, treat as slug
			}
		}
	}

	if slug != "" {
		// Try syncer first (queries auth-api if not cached locally)
		if tenantSyncerInstance != nil {
			resolved, err := tenantSyncerInstance.SyncTenant(r.Context(), slug)
			if err == nil {
				return resolved, nil
			}
		}
	}

	if ok {
		return id, nil // uuid.Nil for platform owner (all tenants)
	}
	return uuid.Nil, errors.New("tenant context required")
}
