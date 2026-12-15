package handlers

import (
	"encoding/json"
	"net/http"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	entreq "github.com/bengobox/inventory-service/internal/ent/requisition"
	entreqline "github.com/bengobox/inventory-service/internal/ent/requisitionline"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
	"github.com/bengobox/inventory-service/internal/modules/stock"
)

// Issuing an approved inventory requisition from stock (C14 contract deliveries). Each inventory
// line leaves the chosen warehouse as a stock adjustment. With a project on the requisition the
// reason is project_issue: treasury books the cost to that project (cost of sales, project
// dimension). Without one it is internal_consumption, expensed as supplies. Lines are issued one
// by one; a line that cannot be issued (short stock, unknown item) is reported and the rest go on.
// The requisition is completed once every line has been issued.

type issueLineResult struct {
	LineID   string  `json:"line_id"`
	SKU      string  `json:"sku,omitempty"`
	Quantity float64 `json:"quantity"`
	Issued   bool    `json:"issued"`
	Error    string  `json:"error,omitempty"`
}

// IssueRequisition handles POST /inventory/requisitions/{reqID}/issue {"warehouse_id": "..."}.
func (h *InventoryExtrasHandler) IssueRequisition(w http.ResponseWriter, r *http.Request) {
	tenantID, rq, ok := h.loadRequisition(w, r)
	if !ok {
		return
	}
	if h.stockSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Stock service is not available")
		return
	}
	if rq.RequestType != entreq.RequestTypeInventory {
		writeError(w, http.StatusBadRequest, "NOT_INVENTORY", "Only an inventory requisition is issued from stock")
		return
	}
	if rq.Status != entreq.StatusApproved {
		writeError(w, http.StatusConflict, "NOT_APPROVED", "Only an approved requisition can be issued")
		return
	}
	var body struct {
		WarehouseID uuid.UUID `json:"warehouse_id"`
		Notes       string    `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.WarehouseID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "MISSING_WAREHOUSE", "warehouse_id is required")
		return
	}
	ctx := r.Context()
	lines, err := h.orm.RequisitionLine.Query().
		Where(entreqline.RequisitionID(rq.ID), entreqline.ItemTypeEQ(entreqline.ItemTypeInventory)).
		All(ctx)
	if err != nil {
		h.log.Error("issue requisition: load lines", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to load the requisition lines")
		return
	}
	if len(lines) == 0 {
		writeError(w, http.StatusBadRequest, "NO_LINES", "This requisition has no stock lines to issue")
		return
	}

	reason := string(stockadjustment.ReasonInternalConsumption)
	if rq.ProjectID != nil && *rq.ProjectID != uuid.Nil {
		reason = string(stockadjustment.ReasonProjectIssue)
	}
	var actor uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok {
		actor, _ = claims.UserID()
	}

	results := make([]issueLineResult, 0, len(lines))
	issued := 0
	for _, l := range lines {
		qty := l.Quantity
		if l.ApprovedQuantity != nil {
			qty = *l.ApprovedQuantity
		}
		res := issueLineResult{LineID: l.ID.String(), Quantity: qty}
		if l.ItemID == nil || qty <= 0 {
			res.Error = "no item or quantity to issue"
			results = append(results, res)
			continue
		}
		itm, ierr := h.orm.Item.Query().Where(entitem.TenantID(tenantID), entitem.ID(*l.ItemID)).Only(ctx)
		if ierr != nil {
			res.Error = "item not found"
			results = append(results, res)
			continue
		}
		res.SKU = itm.Sku
		if _, aerr := h.stockSvc.AdjustStock(ctx, tenantID, stock.AdjustStockRequest{
			SKU:         itm.Sku,
			Adjustment:  -qty,
			Reason:      reason,
			ProjectID:   rq.ProjectID,
			Reference:   rq.ReferenceNumber,
			Notes:       body.Notes,
			AdjustedBy:  actor,
			WarehouseID: body.WarehouseID,
		}); aerr != nil {
			res.Error = aerr.Error()
			results = append(results, res)
			continue
		}
		res.Issued = true
		issued++
		results = append(results, res)
	}

	if issued == len(lines) {
		if _, err := h.orm.Requisition.UpdateOneID(rq.ID).SetStatus(entreq.StatusCompleted).Save(ctx); err != nil {
			h.log.Warn("issue requisition: mark completed", zap.Error(err))
		}
	}
	if issued > 0 {
		payload := map[string]any{
			"id": rq.ID, "reference_number": rq.ReferenceNumber, "warehouse_id": body.WarehouseID.String(),
			"lines_issued": issued, "lines_total": len(lines), "reason": reason,
		}
		if rq.ProjectID != nil {
			payload["project_id"] = rq.ProjectID.String()
		}
		h.publishOutbox(ctx, tenantID, "requisition", rq.ID, "inventory.requisition.issued", payload)
	}
	status := http.StatusOK
	if issued == 0 {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, map[string]any{
		"requisition_id": rq.ID, "issued": issued, "total": len(lines), "completed": issued == len(lines), "lines": results,
	})
}
