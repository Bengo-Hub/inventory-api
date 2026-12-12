package handlers

import (
	"net/http"
	"strconv"

	"go.uber.org/zap"

	entconfig "github.com/bengobox/inventory-service/internal/ent/tenantinventoryconfig"
	"github.com/bengobox/inventory-service/internal/modules/reorder"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

// ReorderSuggestions lists what to order per warehouse from sales velocity (C18).
// GET /inventory/reports/reorder-suggestions?outlet_id=&warehouse_id=&lookback_days=&lead_time_days=&cover_days=
// Scoped like the other stock reports (branch staff see their own outlet). The tenant's
// settings.reorder (else the platform default) applies; query values override it for one look,
// within the same bounds.
func (h *InventoryHandler) ReorderSuggestions(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	ctx := r.Context()
	scope, serr := h.resolveReportScope(r, tenantID)
	if serr != nil {
		writeError(w, serr.status, serr.code, serr.message)
		return
	}

	cfg, _ := h.orm.TenantInventoryConfig.Query().Where(entconfig.TenantID(tenantID)).Only(ctx)
	policy := tenantconfig.ReorderPolicyFor(cfg)
	q := r.URL.Query()
	override := map[string]any{}
	for _, k := range []string{"lookback_days", "lead_time_days", "cover_days"} {
		if v := q.Get(k); v != "" {
			n, cerr := strconv.Atoi(v)
			if cerr != nil {
				writeError(w, http.StatusBadRequest, "INVALID_POLICY", k+" must be a whole number of days")
				return
			}
			override[k] = n
		}
	}
	if len(override) > 0 {
		if verr := tenantconfig.ValidateSettings(map[string]any{"reorder": override}); verr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_POLICY", verr.Error())
			return
		}
		if v, ok := override["lookback_days"].(int); ok {
			policy.LookbackDays = v
		}
		if v, ok := override["lead_time_days"].(int); ok {
			policy.LeadTimeDays = v
		}
		if v, ok := override["cover_days"].(int); ok {
			policy.CoverDays = v
		}
	}

	res, err := reorder.NewService(h.orm).Suggest(ctx, tenantID, scope.warehouseIDs, policy)
	if err != nil {
		h.log.Error("reorder suggestions failed", zap.Error(err), zap.String("tenant_id", tenantID.String()))
		writeError(w, http.StatusInternalServerError, "REORDER_FAILED", "Could not compute reorder suggestions")
		return
	}
	res.ScopeLabel = scope.label
	writeJSON(w, http.StatusOK, res)
}
