package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
	"github.com/bengobox/inventory-service/internal/modules/modifiers"
)

// GetModifierSetup handles GET /inventory/modifier-setup: the kinds of modifier groups with the
// company's wording, and the ready-made groups it can add to dishes.
func (h *InventoryHandler) GetModifierSetup(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	writeJSON(w, http.StatusOK, modifierkinds.Load(r.Context(), h.orm, tenantID))
}

// UpdateModifierSetup handles PUT /inventory/modifier-setup: renames kinds, changes the words
// printed on dockets, or keeps the company's own ready-made groups.
func (h *InventoryHandler) UpdateModifierSetup(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	var req modifierkinds.SaveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "Invalid request body")
		return
	}
	setup, err := modifierkinds.Save(r.Context(), h.orm, tenantID, req)
	if err != nil {
		h.writeModifierError(w, err, "save modifier setup failed", "The changes could not be saved")
		return
	}
	writeJSON(w, http.StatusOK, setup)
}

// AttachModifierGroup handles POST /inventory/modifier-groups/attach: adds one group to many
// dishes. Dishes that already have a group of that name are left as they are.
func (h *InventoryHandler) AttachModifierGroup(w http.ResponseWriter, r *http.Request) {
	if h.modifiersSvc == nil {
		writeError(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", "Modifier groups not enabled")
		return
	}
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	var req modifiers.AttachGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "Invalid request body")
		return
	}
	result, err := h.modifiersSvc.AttachModifierGroup(r.Context(), tenantID, req)
	if err != nil {
		h.writeModifierError(w, err, "attach modifier group failed", "The group could not be added")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// writeModifierError sends a message the person can act on as 400, and anything else as 500.
func (h *InventoryHandler) writeModifierError(w http.ResponseWriter, err error, logged, message string) {
	var invalid *modifierkinds.ValidationError
	if errors.As(err, &invalid) {
		writeError(w, http.StatusBadRequest, "VALIDATION", invalid.Message)
		return
	}
	h.log.Error(logged, zap.Error(err))
	writeError(w, http.StatusInternalServerError, "INTERNAL", message)
}
