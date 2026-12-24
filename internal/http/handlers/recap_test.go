package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Bengo-Hub/httpware/recap"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	invmiddleware "github.com/bengobox/inventory-service/internal/http/middleware"
	"github.com/bengobox/inventory-service/internal/modules/yearrecap"
)

// The refresh reads the JSON body the UI sends ({year, scope, outlet_id}), takes a field the
// body leaves out from the query string, and defaults the year to the one in season. Without a
// cache there is nothing to drop, so a valid request answers 202; a staff refresh needs a user.
func TestRefreshRecapRequest(t *testing.T) {
	h := &InventoryExtrasHandler{log: zap.NewNop()}
	h.SetRecap(yearrecap.NewService(nil, nil, nil, nil))
	tenantID := uuid.New()
	user := &authclient.Claims{Roles: []string{"manager"}}
	user.Subject = uuid.NewString()

	refresh := func(target, body string, claims *authclient.Claims) *httptest.ResponseRecorder {
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if claims != nil {
					req = req.WithContext(authclient.ContextWithClaims(req.Context(), claims))
				}
				next.ServeHTTP(w, req)
			})
		}, invmiddleware.OutletContext)
		r.Post("/api/v1/{tenant}/inventory/recap/refresh", h.RefreshRecap)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/"+tenantID.String()+"/inventory"+target, strings.NewReader(body)))
		return rec
	}

	cases := []struct {
		name   string
		target string
		body   string
		claims *authclient.Claims
		want   int
	}{
		{"business from the body", "/recap/refresh", `{"year": 2025, "scope": "business"}`, user, http.StatusAccepted},
		{"outlet from the body", "/recap/refresh", `{"year": 2025, "scope": "outlet", "outlet_id": "` + uuid.NewString() + `"}`, user, http.StatusAccepted},
		{"own year from the body", "/recap/refresh", `{"year": 2025, "scope": "staff"}`, user, http.StatusAccepted},
		{"query fallback", "/recap/refresh?year=2025&scope=business", ``, user, http.StatusAccepted},
		{"year in season by default", "/recap/refresh", `{"scope": "business"}`, user, http.StatusAccepted},
		{"an outlet refresh needs an outlet", "/recap/refresh", `{"year": 2025, "scope": "outlet"}`, user, http.StatusBadRequest},
		{"bad year", "/recap/refresh", `{"year": 1999}`, user, http.StatusBadRequest},
		{"bad body", "/recap/refresh", `{"year": `, user, http.StatusBadRequest},
		{"own year needs a user", "/recap/refresh", `{"year": 2025, "scope": "staff"}`, nil, http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if rec := refresh(c.target, c.body, c.claims); rec.Code != c.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// The recap follows the stock reports' outlet rule: branch staff pinned to an outlet only ever
// get that outlet, even when they ask for the business or name another outlet; a manager gets
// the business, or the outlet they name.
func TestRecapTarget(t *testing.T) {
	home, other := uuid.New(), uuid.New()
	clerk := &authclient.Claims{Roles: []string{"stock_clerk"}, OutletID: home.String(), OutletIDs: []string{home.String()}}
	manager := &authclient.Claims{Roles: []string{"manager"}}

	resolve := func(claims *authclient.Claims, scope, outlet string) (recap.Scope, uuid.UUID, *reportScopeError) {
		var (
			gotScope   recap.Scope
			gotSubject uuid.UUID
			gotErr     *reportScopeError
		)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/shop/inventory/recap", nil)
		req = req.WithContext(authclient.ContextWithClaims(req.Context(), claims))
		invmiddleware.OutletContext(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			gotScope, gotSubject, gotErr = recapTarget(r, scope, outlet)
		})).ServeHTTP(httptest.NewRecorder(), req)
		return gotScope, gotSubject, gotErr
	}

	cases := []struct {
		name        string
		claims      *authclient.Claims
		scope       string
		outlet      string
		wantScope   recap.Scope
		wantSubject uuid.UUID
		wantStatus  int
	}{
		{"clerk asking for the business gets the home outlet", clerk, "business", "", recap.ScopeOutlet, home, 0},
		{"clerk naming another outlet still gets the home outlet", clerk, "outlet", other.String(), recap.ScopeOutlet, home, 0},
		{"manager gets the business", manager, "", "", recap.ScopeBusiness, uuid.Nil, 0},
		{"manager names an outlet", manager, "outlet", other.String(), recap.ScopeOutlet, other, 0},
		{"an outlet recap needs an outlet", manager, "outlet", "", "", uuid.Nil, http.StatusBadRequest},
		{"unknown scope", manager, "customer", "", "", uuid.Nil, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scope, subject, err := resolve(c.claims, c.scope, c.outlet)
			if c.wantStatus != 0 {
				if err == nil || err.status != c.wantStatus {
					t.Fatalf("want status %d, got %+v", c.wantStatus, err)
				}
				return
			}
			if err != nil || scope != c.wantScope || subject != c.wantSubject {
				t.Fatalf("got %s %s %+v, want %s %s", scope, subject, err, c.wantScope, c.wantSubject)
			}
		})
	}
}
