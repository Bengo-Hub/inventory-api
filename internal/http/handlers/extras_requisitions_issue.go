package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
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
// The requisition is completed once every line has been issued; when the other lines are on a
// purchase order it becomes ordered.
//
// Issuing again after a partial issue only takes out the lines still open, and the requisition
// row stays locked for the whole call (see extras_requisitions_fulfilment.go).

type issueLineResult struct {
	LineID   string  `json:"line_id"`
	SKU      string  `json:"sku,omitempty"`
	Name     string  `json:"name,omitempty"`
	Quantity float64 `json:"quantity"`
	// Issued is true when the line has left stock, in this call or in an earlier one.
	Issued bool `json:"issued"`
	// Ordered is true when the line is on a purchase order instead.
	Ordered bool   `json:"ordered,omitempty"`
	Error   string `json:"error,omitempty"`
}

// IssueRequisition handles POST /inventory/requisitions/{reqID}/issue {"warehouse_id": "..."}.
//
//	@Summary      Issue an approved inventory requisition from stock
//	@Description  Takes every open line out of the chosen warehouse. Lines that are short are reported and can be issued later; lines already issued or ordered are left alone.
//	@Tags         Procurement
//	@Accept       json
//	@Produce      json
//	@Param        reqID  path      string  true  "Requisition ID"
//	@Param        body   body      object  true  "warehouse_id and optional notes"
//	@Success      200    {object}  map[string]interface{}
//	@Failure      400    {object}  map[string]string
//	@Failure      404    {object}  map[string]string
//	@Failure      409    {object}  map[string]string
//	@Failure      422    {object}  map[string]interface{}
//	@Security     bearerAuth
//	@Router       /{tenant}/inventory/requisitions/{reqID}/issue [post]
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

	fail := func(step string, err error) {
		h.log.Error("issue requisition: "+step, zap.String("requisition_id", rq.ID.String()), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "The requisition could not be issued. Try again; lines already issued are not taken out twice")
	}
	tx, err := h.orm.Tx(ctx)
	if err != nil {
		fail("begin", err)
		return
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed

	locked, err := lockApprovedRequisition(ctx, tx, rq)
	if err != nil {
		fail("lock", err)
		return
	}
	if !locked {
		writeError(w, http.StatusConflict, "NOT_APPROVED", "This requisition has already been issued or ordered")
		return
	}
	lines, err := requisitionLines(ctx, tx.Client(), rq)
	if err != nil {
		fail("load lines", err)
		return
	}
	if len(lines) == 0 {
		writeError(w, http.StatusBadRequest, "NO_LINES", "This requisition has no stock lines to issue")
		return
	}
	done, err := requisitionFulfilment(ctx, tx.Client(), rq, lines)
	if err != nil {
		fail("read earlier issues and orders", err)
		return
	}
	items, err := h.requisitionItems(ctx, tenantID, lines)
	if err != nil {
		fail("load items", err)
		return
	}

	req := stock.AdjustStockRequest{
		Reason:      string(stockadjustment.ReasonInternalConsumption),
		ProjectID:   rq.ProjectID,
		Reference:   rq.ReferenceNumber,
		Notes:       body.Notes,
		WarehouseID: body.WarehouseID,
	}
	if rq.ProjectID != nil && *rq.ProjectID != uuid.Nil {
		req.Reason = string(stockadjustment.ReasonProjectIssue)
	}
	if actor, ok := actingUserID(r); ok {
		req.AdjustedBy = actor
	}

	results := make([]issueLineResult, 0, len(lines))
	issued, issuedNow := 0, 0
	for _, l := range lines {
		res := issueLineResult{LineID: l.ID.String(), Quantity: requisitionLineQty(l)}
		var itm *ent.Item
		if l.ItemID != nil {
			itm = items[*l.ItemID]
		}
		if itm != nil {
			res.SKU, res.Name = itm.Sku, itm.Name
		}
		switch done[l.ID] {
		case lineIssued:
			res.Issued = true
		case lineOrdered:
			res.Ordered = true
		default:
			if res.Error = h.issueLine(ctx, tenantID, l, itm, req); res.Error == "" {
				res.Issued = true
				done[l.ID] = lineIssued
				issuedNow++
			}
		}
		if res.Issued {
			issued++
		}
		results = append(results, res)
	}

	status, finished := fulfilledStatus(lines, done)
	if finished {
		if err := tx.Requisition.UpdateOneID(rq.ID).SetStatus(status).Exec(ctx); err != nil {
			fail("set status", err)
			return
		}
	} else {
		status = entreq.StatusApproved
	}
	if issuedNow > 0 || finished {
		payload := map[string]any{
			"id": rq.ID, "reference_number": rq.ReferenceNumber, "warehouse_id": body.WarehouseID.String(),
			"lines_issued": issued, "lines_total": len(lines), "status": status, "reason": req.Reason,
		}
		if rq.ProjectID != nil {
			payload["project_id"] = rq.ProjectID.String()
		}
		if err := createOutboxEvent(ctx, tx.Client(), tenantID, "requisition", rq.ID, "inventory.requisition.issued", payload); err != nil {
			fail("write event", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail("commit", err)
		return
	}
	code := http.StatusOK
	if issued == 0 {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, map[string]any{
		"requisition_id": rq.ID, "issued": issued, "total": len(lines), "status": status,
		"completed": finished, "lines": results,
	})
}

// issueLine takes one open line out of the warehouse. It returns why it could not, or "".
func (h *InventoryExtrasHandler) issueLine(ctx context.Context, tenantID uuid.UUID, l *ent.RequisitionLine, itm *ent.Item, req stock.AdjustStockRequest) string {
	qty := requisitionLineQty(l)
	if l.ItemType != entreqline.ItemTypeInventory || l.ItemID == nil || qty <= 0 {
		return "no item or quantity to issue"
	}
	if itm == nil {
		return "item not found"
	}
	// Goods that are not on the shelf cannot be handed out. A plain adjustment may take stock
	// below zero, so the check belongs here. Stock held for other orders does not count.
	available, err := h.availableAt(ctx, tenantID, itm.ID, req.WarehouseID)
	if err != nil {
		h.log.Error("issue requisition: read stock", zap.String("sku", itm.Sku), zap.Error(err))
		return "stock could not be read, try again"
	}
	if available+requisitionQtyTolerance < qty {
		return fmt.Sprintf("only %s available in this warehouse", formatQty(math.Max(available, 0)))
	}
	req.SKU, req.Adjustment = itm.Sku, -qty
	if _, err := h.stockSvc.AdjustStock(ctx, tenantID, req); err != nil {
		h.log.Warn("issue requisition: line not issued", zap.String("sku", itm.Sku), zap.Error(err))
		return err.Error()
	}
	return ""
}

// availableAt is the item's unreserved stock in one warehouse; no balance row means none.
func (h *InventoryExtrasHandler) availableAt(ctx context.Context, tenantID, itemID, warehouseID uuid.UUID) (float64, error) {
	bal, err := h.orm.InventoryBalance.Query().
		Where(inventorybalance.TenantID(tenantID), inventorybalance.ItemID(itemID), inventorybalance.WarehouseID(warehouseID)).
		First(ctx)
	if ent.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return bal.Available, nil
}

// requisitionItems loads the tenant's items the lines refer to, by id.
func (h *InventoryExtrasHandler) requisitionItems(ctx context.Context, tenantID uuid.UUID, lines []*ent.RequisitionLine) (map[uuid.UUID]*ent.Item, error) {
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.ItemID != nil {
			ids = append(ids, *l.ItemID)
		}
	}
	out := make(map[uuid.UUID]*ent.Item, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := h.orm.Item.Query().Where(entitem.TenantID(tenantID), entitem.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, it := range rows {
		out[it.ID] = it
	}
	return out, nil
}
