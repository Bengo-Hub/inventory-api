package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	invmiddleware "github.com/bengobox/inventory-service/internal/http/middleware"
	"github.com/bengobox/inventory-service/internal/modules/rbac"
	"github.com/bengobox/inventory-service/internal/modules/yearrecap"
)

// featureYearRecap is the plan feature behind the Year in Review (on every plan; a gating
// exempt tenant passes through claims.FeatureEnabled).
const featureYearRecap = "year_recap"

// SetRecap turns on the Year in Review routes.
func (h *InventoryExtrasHandler) SetRecap(svc *yearrecap.Service) { h.recap = svc }

// recapPermission guards the business and outlet recaps: they summarise the tenant's stock
// movement, so they need the same consumptions view permission as the movement records.
func (h *InventoryExtrasHandler) recapPermission() func(http.Handler) http.Handler {
	if h.rbacSvc == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return invmiddleware.RequirePermission(h.rbacSvc, h.log, rbac.PermConsumptionsView)
}

// recapAllowed runs the recap permission check without answering the request, so the launcher
// can fall back to the caller's own year instead of refusing.
func (h *InventoryExtrasHandler) recapAllowed(r *http.Request) bool {
	allowed := false
	h.recapPermission()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { allowed = true })).
		ServeHTTP(discardResponse{}, r)
	return allowed
}

// discardResponse swallows the refusal recapAllowed's probe would have written.
type discardResponse struct{}

func (discardResponse) Header() http.Header         { return http.Header{} }
func (discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (discardResponse) WriteHeader(int)             {}

// registerRecapRoutes mounts the Year in Review. Every route is signed in (the tenant group
// authenticates every request that is not a public catalogue read, and getAuth repeats it
// here as on the other feature routes) and behind the year_recap feature. The business and
// outlet recaps need the permission; a person's own year needs none. The launcher and refresh
// check the permission themselves: the launcher serves the caller's own year without it, and a
// staff refresh needs none.
func (h *InventoryExtrasHandler) registerRecapRoutes(r chi.Router) {
	if h.recap == nil {
		return
	}
	getAuth := h.featureGetAuth()
	feat := authclient.RequireFeatureCode(featureYearRecap)
	r.With(getAuth, feat, h.recapPermission()).Get("/inventory/recap", h.GetRecap)
	r.With(getAuth, feat).Get("/inventory/recap/launcher", h.GetRecapLauncher)
	r.With(getAuth, feat).Get("/inventory/recap/me", h.GetMyRecap)
	r.With(getAuth, feat).Post("/inventory/recap/refresh", h.RefreshRecap)
}

// recapYear is ?year=, or the year in season, or the current year.
func (h *InventoryExtrasHandler) recapYear(r *http.Request, tenantID uuid.UUID) (int, bool) {
	raw := r.URL.Query().Get("year")
	if raw == "" {
		st := h.recap.Settings(r.Context(), tenantID)
		if y, ok := st.LauncherYear(time.Now()); ok {
			return y, true
		}
		return st.CurrentYear(time.Now()), true
	}
	y, err := strconv.Atoi(raw)
	return y, err == nil && y >= 2000 && y <= 9999
}

// recapTarget resolves the business or outlet recap a request asks for, with the rule the
// stock reports follow (reportOutlet): branch staff pinned to an outlet only ever see that
// outlet, even when they ask for the business; others name the outlet with outlet_id or the
// top-nav outlet.
func recapTarget(r *http.Request, scope, outletParam string) (recap.Scope, uuid.UUID, *reportScopeError) {
	pinned := invmiddleware.GetOutletID(r.Context())
	restricted := invmiddleware.IsRestrictedUser(r.Context())
	raw := pinned
	if !restricted && outletParam != "" {
		raw = outletParam
	}
	switch scope {
	case "", string(recap.ScopeBusiness):
		if restricted {
			if id, err := uuid.Parse(pinned); err == nil && id != uuid.Nil {
				return recap.ScopeOutlet, id, nil
			}
		}
		return recap.ScopeBusiness, uuid.Nil, nil
	case string(recap.ScopeOutlet):
		if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
			return recap.ScopeOutlet, id, nil
		}
		return "", uuid.Nil, &reportScopeError{http.StatusBadRequest, "OUTLET_REQUIRED", "outlet_id is required for an outlet recap"}
	}
	return "", uuid.Nil, &reportScopeError{http.StatusBadRequest, "INVALID_SCOPE", "scope must be business or outlet"}
}

// GetRecap godoc
// @Summary Year in Review
// @Description The business's or one outlet's stock year in the shared recap shape, or null when that year is not open yet.
// @Tags Inventory
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Param year query int false "Recap year (defaults to the year in season)"
// @Param scope query string false "business (default) or outlet"
// @Param outlet_id query string false "Outlet for scope=outlet"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/inventory/recap [get]
func (h *InventoryExtrasHandler) GetRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	year, ok := h.recapYear(r, tenantID)
	if !ok {
		writeError(w, http.StatusBadRequest, "INVALID_YEAR", "Invalid year")
		return
	}
	scope, subject, serr := recapTarget(r, r.URL.Query().Get("scope"), r.URL.Query().Get("outlet_id"))
	if serr != nil {
		writeError(w, serr.status, serr.code, serr.message)
		return
	}
	var out *recap.Recap
	if scope == recap.ScopeOutlet {
		out, err = h.recap.Outlet(r.Context(), tenantID, subject, year)
	} else {
		out, err = h.recap.Business(r.Context(), tenantID, year)
	}
	if err != nil {
		h.log.Error("year recap failed", zap.String("tenant_id", tenantID.String()), zap.String("scope", string(scope)), zap.Int("year", year), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "RECAP_FAILED", "The year recap could not be computed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GetRecapLauncher godoc
// @Summary Year in Review launcher
// @Description The recap the dashboard banner promotes now, or null outside the season: the business's (the caller's outlet for branch staff) for a caller with the recap permission, otherwise the caller's own year (null when staff recaps are off). The recap's scope says which.
// @Tags Inventory
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/inventory/recap/launcher [get]
func (h *InventoryExtrasHandler) GetRecapLauncher(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	scope, subject, _ := recapTarget(r, "", "") // the business scope never fails
	if !h.recapAllowed(r) {
		// Without the permission the banner promotes only the caller's own year, never the
		// business figures.
		id, ok := recapUser(r)
		if !ok {
			writeJSON(w, http.StatusOK, nil)
			return
		}
		scope, subject = recap.ScopeStaff, id
	}
	out, err := h.recap.Launcher(r.Context(), tenantID, scope, subject)
	if err != nil {
		h.log.Error("year recap launcher failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "RECAP_FAILED", "The year recap could not be computed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GetMyRecap godoc
// @Summary The signed-in staff member's own Year in Review
// @Description Stock counts, adjustments and deliveries received by the caller, or null when the year is not open or staff recaps are off.
// @Tags Inventory
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Param year query int false "Recap year (defaults to the year in season)"
// @Success 200 {object} recap.Recap
// @Router /{tenant}/inventory/recap/me [get]
func (h *InventoryExtrasHandler) GetMyRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	userID, ok := recapUser(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "A signed-in user is required")
		return
	}
	year, ok := h.recapYear(r, tenantID)
	if !ok {
		writeError(w, http.StatusBadRequest, "INVALID_YEAR", "Invalid year")
		return
	}
	out, err := h.recap.Staff(r.Context(), tenantID, userID, year)
	if err != nil {
		h.log.Error("staff year recap failed", zap.String("tenant_id", tenantID.String()), zap.Int("year", year), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "RECAP_FAILED", "The year recap could not be computed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// recapUser is the signed-in user behind the request (never a service caller).
func recapUser(r *http.Request) (uuid.UUID, bool) {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims.IsService {
		return uuid.Nil, false
	}
	id, err := claims.UserID()
	return id, err == nil && id != uuid.Nil
}

type refreshRecapRequest struct {
	Year     int    `json:"year"`
	Scope    string `json:"scope"`
	OutletID string `json:"outlet_id"`
}

// readRefreshRequest reads the JSON body {year, scope, outlet_id}, falling back to the same
// names in the query string for a field the body leaves out, and to the year in season.
func (h *InventoryExtrasHandler) readRefreshRequest(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) (refreshRecapRequest, bool) {
	var body refreshRecapRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "INVALID_BODY", "The body must be JSON: {year, scope, outlet_id}")
			return body, false
		}
	}
	q := r.URL.Query()
	if body.Scope == "" {
		body.Scope = q.Get("scope")
	}
	if body.OutletID == "" {
		body.OutletID = q.Get("outlet_id")
	}
	if body.Year == 0 {
		y, ok := h.recapYear(r, tenantID)
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID_YEAR", "A valid year is required")
			return body, false
		}
		body.Year = y
	}
	if body.Year < 2000 || body.Year > 9999 {
		writeError(w, http.StatusBadRequest, "INVALID_YEAR", "A valid year is required")
		return body, false
	}
	return body, true
}

// RefreshRecap godoc
// @Summary Recompute a Year in Review
// @Description Drops the cached recap so the next read computes it again (202), or 429 with Retry-After and retry_after_seconds inside the refresh cooldown. The JSON body is {year, scope, outlet_id}; scope is business (default), outlet or staff (the caller's own year, no permission needed). A field left out of the body is read from the query string; the year defaults to the year in season.
// @Tags Inventory
// @Accept json
// @Produce json
// @Param tenant path string true "Tenant slug"
// @Param body body refreshRecapRequest false "Year and scope"
// @Success 202 {object} map[string]string
// @Failure 429 {object} map[string]any
// @Router /{tenant}/inventory/recap/refresh [post]
func (h *InventoryExtrasHandler) RefreshRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	body, ok := h.readRefreshRequest(w, r, tenantID)
	if !ok {
		return
	}
	scope, subject := recap.ScopeStaff, uuid.Nil
	if body.Scope == string(recap.ScopeStaff) {
		id, ok := recapUser(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "A signed-in user is required")
			return
		}
		subject = id
	} else {
		var serr *reportScopeError
		if scope, subject, serr = recapTarget(r, body.Scope, body.OutletID); serr != nil {
			writeError(w, serr.status, serr.code, serr.message)
			return
		}
	}
	run := func(w http.ResponseWriter, r *http.Request) {
		wait, err := h.recap.Refresh(r.Context(), tenantID, scope, subject, body.Year)
		if errors.Is(err, yearrecap.ErrRefreshTooSoon) {
			secs := int(math.Ceil(wait.Seconds()))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"code": "RECAP_REFRESH_TOO_SOON", "message": "The recap was refreshed a moment ago; try again shortly",
				"retry_after_seconds": secs,
			})
			return
		}
		if err != nil {
			h.log.Error("year recap refresh failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
			writeError(w, http.StatusInternalServerError, "RECAP_FAILED", "The recap could not be refreshed")
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
	}
	if scope == recap.ScopeStaff {
		run(w, r)
		return
	}
	h.recapPermission()(http.HandlerFunc(run)).ServeHTTP(w, r)
}
