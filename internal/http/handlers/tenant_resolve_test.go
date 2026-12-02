package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// resolveFor runs ResolveTenantForRequest under /api/v1/{tenant}, with claims set after the tenant
// middleware the way production does it (TenantV2 runs before authentication, so the context never
// carries the platform-owner flag on its own).
func resolveFor(t *testing.T, path string, claims *authclient.Claims, ctxSlug string) (uuid.UUID, bool) {
	t.Helper()
	var id uuid.UUID
	var ok bool
	r := chi.NewRouter()
	r.Route("/api/v1/{tenant}", func(tenant chi.Router) {
		tenant.Get("/inventory/recipes", func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			if ctxSlug != "" {
				ctx = context.WithValue(ctx, httpware.TenantSlugKey, ctxSlug)
			}
			if claims != nil {
				ctx = authclient.ContextWithClaims(ctx, claims)
			}
			id, ok = ResolveTenantForRequest(req.WithContext(ctx))
		})
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	return id, ok
}

func TestResolveTenantPlatformOwnerOverride(t *testing.T) {
	owner := &authclient.Claims{TenantID: demoID, TenantSlug: demoSlug, IsPlatformOwner: true}
	admin := &authclient.Claims{TenantID: demoID, TenantSlug: demoSlug}

	// ?tenantId= is honoured for a platform owner even though the context flag was never set.
	if id, ok := resolveFor(t, "/api/v1/urban-loft/inventory/recipes?tenantId="+otherID, owner, "urban-loft"); !ok || id.String() != otherID {
		t.Fatalf("owner ?tenantId=: got %v %v, want %s", id, ok, otherID)
	}
	// A UUID in the path wins.
	if id, ok := resolveFor(t, "/api/v1/"+otherID+"/inventory/recipes", owner, ""); !ok || id.String() != otherID {
		t.Fatalf("owner UUID path: got %v %v", id, ok)
	}
	// A normal user cannot redirect with ?tenantId=.
	if id, ok := resolveFor(t, "/api/v1/"+demoSlug+"/inventory/recipes?tenantId="+otherID, admin, demoSlug); !ok || id.String() != demoID {
		t.Fatalf("admin ?tenantId= must be ignored: got %v %v", id, ok)
	}
	// The owner on its own slug still means all tenants.
	if id, ok := resolveFor(t, "/api/v1/"+demoSlug+"/inventory/recipes", owner, demoSlug); !ok || id != uuid.Nil {
		t.Fatalf("owner own slug: got %v %v, want all tenants", id, ok)
	}
}
