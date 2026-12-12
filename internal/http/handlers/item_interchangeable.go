package handlers

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/audit"
	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/item"
	invmiddleware "github.com/bengobox/inventory-service/internal/http/middleware"
	"github.com/bengobox/inventory-service/internal/modules/interchangeable"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

// outletScoper is the part of items.Service that maps an outlet to the warehouses it sells from.
type outletScoper interface {
	OutletScope(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) ([]uuid.UUID, bool, map[uuid.UUID]struct{}, error)
}

func (h *InventoryHandler) interchangeableEnabled(ctx context.Context, tenantID uuid.UUID) bool {
	cfg := tenantconfig.Get(ctx, h.orm, tenantID)
	return cfg != nil && interchangeable.Enabled(cfg.Settings)
}

// GetItemAlternatives handles GET /{tenant}/inventory/items/{itemId}/alternatives?outlet_id=
// (C37): the items that can be sold in place of this one, with their stock at the outlet (the
// X-Outlet-ID header when no outlet_id is given; every warehouse when neither is set). Returns
// enabled=false and no items while the tenant has the feature off.
func (h *InventoryHandler) GetItemAlternatives(w http.ResponseWriter, r *http.Request) {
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
	if !h.interchangeableEnabled(ctx, tenantID) {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "items": []any{}})
		return
	}
	var warehouses map[uuid.UUID]struct{}
	outlet := r.URL.Query().Get("outlet_id")
	if outlet == "" {
		outlet = invmiddleware.GetOutletID(ctx)
	}
	if oid, perr := uuid.Parse(outlet); perr == nil {
		if sc, ok := h.itemsSvc.(outletScoper); ok {
			if _, _, wh, serr := sc.OutletScope(ctx, tenantID, &oid); serr == nil {
				warehouses = wh
			}
		}
	}
	link, alts, err := interchangeable.Alternatives(ctx, h.orm, tenantID, itemID, warehouses)
	if ent.IsNotFound(err) {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Item not found")
		return
	}
	if err != nil {
		h.log.Error("item alternatives", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to load alternatives")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "link": linkDTO(link), "items": alts})
}

type interchangeableInput struct {
	Group        string   `json:"group"`
	Alternatives []string `json:"alternatives"`
}

func linkDTO(l interchangeable.Link) map[string]any {
	ids := make([]string, 0, len(l.Alternatives))
	for _, id := range l.Alternatives {
		ids = append(ids, id.String())
	}
	return map[string]any{"group": l.Group, "alternatives": ids}
}

// SetItemInterchangeable handles PUT /{tenant}/inventory/items/{itemId}/interchangeable (C37):
// sets the item's substitute group and one-way alternatives (an empty body clears them). Every
// alternative must be an item of the same tenant. Audited with before and after.
func (h *InventoryHandler) SetItemInterchangeable(w http.ResponseWriter, r *http.Request) {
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
	var in interchangeableInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "Invalid request body")
		return
	}
	link := interchangeable.Link{Group: in.Group}
	for _, s := range in.Alternatives {
		id, perr := uuid.Parse(s)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ALTERNATIVE", "Alternatives must be item ids")
			return
		}
		link.Alternatives = append(link.Alternatives, id)
	}
	if verr := interchangeable.Validate(link, itemID); verr != nil {
		writeError(w, http.StatusUnprocessableEntity, "INVALID_LINK", verr.Error())
		return
	}
	link = interchangeable.Normalize(link)
	ctx := r.Context()
	if len(link.Alternatives) > 0 {
		n, cerr := h.orm.Item.Query().Where(item.TenantID(tenantID), item.IDIn(link.Alternatives...)).Count(ctx)
		if cerr != nil || n != len(link.Alternatives) {
			writeError(w, http.StatusUnprocessableEntity, "INVALID_ALTERNATIVE", "Every alternative must be one of your items")
			return
		}
	}
	itm, err := h.orm.Item.Query().Where(item.TenantID(tenantID), item.ID(itemID)).Only(ctx)
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Item not found")
		return
	}
	before := interchangeable.Read(itm.Metadata)
	if _, err := itm.Update().SetMetadata(interchangeable.Write(itm.Metadata, link)).Save(ctx); err != nil {
		h.log.Error("set interchangeable link", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to save")
		return
	}
	if h.auditSvc != nil {
		h.auditSvc.Record(ctx, audit.Entry{
			TenantID:    tenantID,
			ActorUserID: actorFromContext(ctx),
			Action:      "item.interchangeable_set",
			EntityType:  "item",
			EntityID:    itemID.String(),
			Before:      linkDTO(before),
			After:       linkDTO(link),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"item_id": itemID, "link": linkDTO(link)})
}
