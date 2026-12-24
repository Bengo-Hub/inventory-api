package handlers

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/modules/breakbulk"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

// ListBreakBulkChildren handles GET /{tenant}/inventory/items/{itemId}/break-bulk/children: the
// loose items that open from this sealed pack (their metadata.break_bulk points at it), with how
// many loose units one pack holds, and whether the sale path opens packs for the tenant.
func (h *InventoryHandler) ListBreakBulkChildren(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	itemID, err := uuid.Parse(chi.URLParam(r, "itemId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ITEM", "Invalid item ID")
		return
	}
	ctx := r.Context()
	children, err := breakbulk.Children(ctx, h.orm, tenantID, itemID)
	if err != nil {
		h.log.Error("break-bulk children", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to load the items this pack opens into")
		return
	}
	var settings map[string]any
	if cfg := tenantconfig.Get(ctx, h.orm, tenantID); cfg != nil {
		settings = cfg.Settings
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"auto_break_bulk": breakbulk.Enabled(settings),
		"items":           children,
	})
}
