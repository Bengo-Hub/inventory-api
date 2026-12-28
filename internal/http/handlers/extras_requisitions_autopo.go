package handlers

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/predicate"
	entreqline "github.com/bengobox/inventory-service/internal/ent/requisitionline"
	entwarehouse "github.com/bengobox/inventory-service/internal/ent/warehouse"
	"github.com/bengobox/inventory-service/internal/modules/documents"
)

// requisitionPOLine is one requisition line ready to be ordered.
type requisitionPOLine struct {
	line   *ent.RequisitionLine
	itemID uuid.UUID
}

// requisitionPO describes one purchase order raised from a requisition.
type requisitionPO struct {
	supplierID  uuid.UUID
	warehouseID uuid.UUID
	currency    string
	payTermDays *int
	shipping    float64
	notes       string
	createdBy   uuid.UUID
	auto        bool // raised by the approval itself, not by a buyer
	lines       []requisitionPOLine
}

// autoCreatePOsFromRequisition raises draft purchase order(s) from an approved
// requisition, grouping orderable lines by supplier (one PO per vendor). It covers
// every request type:
//   - inventory / external lines are ordered against their linked Item (external
//     lines carry an item_id because the request form resolves them to an existing
//     or newly-created inventory item);
//   - service lines are ordered against a SERVICE-type Item resolved from the
//     service description (created on the fly if needed), so a service engagement
//     also produces a PO the buyer can send and reconcile.
//
// All orders are written in one transaction with the requisition row locked, and lines that are
// already issued or ordered are left out, so two approvals at once never order twice. The
// requisition becomes "ordered" only when no line is left open. Lines without a supplier stay
// open on an "approved" requisition: staff order them by hand or issue them from stock.
//
// A project's stock request whose goods are all on the shelf is not ordered here, because issuing
// them to the project is the normal next step; staff can still order instead.
func (h *InventoryExtrasHandler) autoCreatePOsFromRequisition(ctx context.Context, tenantID uuid.UUID, rq *ent.Requisition) {
	log := h.log.With(zap.String("requisition", rq.ID.String()))
	warehouseID := h.resolveDeliveryWarehouse(ctx, tenantID, rq.OutletID)
	if warehouseID == uuid.Nil {
		log.Warn("auto-PO: no delivery warehouse; requisition left approved for manual conversion")
		return
	}
	lines, err := requisitionLines(ctx, h.orm, rq)
	if err != nil {
		log.Error("auto-PO: load lines", zap.Error(err))
		return
	}
	if rq.ProjectID != nil && h.stockCovers(ctx, tenantID, warehouseID, lines) {
		log.Info("auto-PO: the project's goods are in stock; requisition left approved to be issued")
		return
	}

	// One order per supplier, in the order the suppliers first appear on the requisition.
	var suppliers []uuid.UUID
	bySupplier := map[uuid.UUID][]requisitionPOLine{}
	for _, l := range lines {
		itemID, ok := h.resolveLineItemID(ctx, tenantID, l)
		if !ok {
			continue
		}
		supplier := h.resolveLineSupplier(ctx, tenantID, l, itemID)
		if supplier == uuid.Nil {
			continue
		}
		if _, seen := bySupplier[supplier]; !seen {
			suppliers = append(suppliers, supplier)
		}
		bySupplier[supplier] = append(bySupplier[supplier], requisitionPOLine{line: l, itemID: itemID})
	}
	if len(suppliers) == 0 {
		log.Info("auto-PO: no orderable lines (missing item or supplier); requisition left approved",
			zap.Int("lines", len(lines)))
		return
	}

	orders := make([]requisitionPO, 0, len(suppliers))
	for _, s := range suppliers {
		orders = append(orders, requisitionPO{
			supplierID: s, warehouseID: warehouseID, currency: "KES", auto: true, lines: bySupplier[s],
			notes: fmt.Sprintf("Auto-created from requisition %s on approval", rq.ReferenceNumber),
		})
	}
	if _, _, err := h.orderRequisition(ctx, tenantID, rq, orders); err != nil {
		log.Error("auto-PO: purchase orders not created; requisition left approved for manual conversion", zap.Error(err))
	}
}

// orderRequisition writes the purchase orders for a requisition's open lines in one transaction
// and marks the requisition ordered once no line is left open. It returns the orders written and
// how many lines are still open. No order and no error means every line was already dealt with,
// or the requisition is no longer approved.
func (h *InventoryExtrasHandler) orderRequisition(ctx context.Context, tenantID uuid.UUID, rq *ent.Requisition, orders []requisitionPO) ([]*ent.PurchaseOrder, int, error) {
	tx, err := h.orm.Tx(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed
	locked, err := lockApprovedRequisition(ctx, tx, rq)
	if err != nil || !locked {
		return nil, 0, err
	}
	lines, err := requisitionLines(ctx, tx.Client(), rq)
	if err != nil {
		return nil, 0, err
	}
	done, err := requisitionFulfilment(ctx, tx.Client(), rq, lines)
	if err != nil {
		return nil, 0, err
	}

	var created []*ent.PurchaseOrder
	for _, in := range orders {
		open := make([]requisitionPOLine, 0, len(in.lines))
		for _, l := range in.lines {
			if done[l.line.ID] == lineOpen && requisitionLineQty(l.line) > 0 {
				open = append(open, l)
				done[l.line.ID] = lineOrdered
			}
		}
		if len(open) == 0 {
			continue
		}
		in.lines = open
		po, err := h.createRequisitionPO(ctx, tx, tenantID, rq, in)
		if err != nil {
			return nil, 0, err
		}
		created = append(created, po)
	}

	left := 0
	for _, l := range lines {
		if done[l.ID] == lineOpen {
			left++
		}
	}
	if status, finished := fulfilledStatus(lines, done); finished {
		if err := tx.Requisition.UpdateOneID(rq.ID).SetStatus(status).Exec(ctx); err != nil {
			return nil, 0, err
		}
		if err := createOutboxEvent(ctx, tx.Client(), tenantID, "requisition", rq.ID, "inventory.requisition.ordered", map[string]any{
			"id": rq.ID, "reference_number": rq.ReferenceNumber, "purchase_orders": len(created),
		}); err != nil {
			return nil, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return created, left, nil
}

// createRequisitionPO writes one draft purchase order with its lines and its created event.
func (h *InventoryExtrasHandler) createRequisitionPO(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, rq *ent.Requisition, in requisitionPO) (*ent.PurchaseOrder, error) {
	poNumber := "PO-" + strings.ToUpper(uuid.New().String()[:8])
	if h.docSvc != nil {
		if n, err := h.docSvc.Seq().GenerateNumber(ctx, tenantID, documents.DocTypePurchaseOrder); err == nil && n != "" {
			poNumber = n
		}
	}
	price := func(l *ent.RequisitionLine) float64 {
		if l.EstimatedPrice != nil {
			return *l.EstimatedPrice
		}
		return 0
	}
	var total float64
	for _, l := range in.lines {
		total += roundDecimal(price(l.line) * requisitionLineQty(l.line))
	}
	create := tx.PurchaseOrder.Create().
		SetTenantID(tenantID).
		SetSupplierID(in.supplierID).
		SetWarehouseID(in.warehouseID).
		SetPoNumber(poNumber).
		SetCurrency(in.currency).
		SetRequisitionID(rq.ID).
		SetNillableProjectID(rq.ProjectID). // carry the project so treasury attributes the cost
		SetNillablePayTermDays(in.payTermDays).
		SetAdditionalShippingCharges(in.shipping).
		SetTotalAmount(roundDecimal(total)).
		SetNotes(in.notes)
	if in.createdBy != uuid.Nil {
		create = create.SetCreatedBy(in.createdBy)
	}
	po, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create purchase order: %w", err)
	}
	for _, l := range in.lines {
		qty, unit := requisitionLineQty(l.line), price(l.line)
		if err := tx.PurchaseOrderLine.Create().
			SetPoID(po.ID).
			SetItemID(l.itemID).
			SetQuantityOrdered(qty).
			SetUnitPrice(unit).
			SetTotalPrice(roundDecimal(unit * qty)).
			Exec(ctx); err != nil {
			return nil, fmt.Errorf("create purchase order line: %w", err)
		}
		// A service line gets its item only now. Keep it on the line, so the order is recognised
		// as covering it.
		if l.line.ItemID == nil {
			if err := tx.RequisitionLine.UpdateOneID(l.line.ID).SetItemID(l.itemID).Exec(ctx); err != nil {
				return nil, fmt.Errorf("link requisition line to its item: %w", err)
			}
		}
	}
	payload := map[string]any{
		"id": po.ID, "po_number": po.PoNumber, "supplier_id": in.supplierID, "total_amount": po.TotalAmount,
		"from_requisition_id": rq.ID,
	}
	if in.auto {
		payload["auto"] = true
	}
	if err := createOutboxEvent(ctx, tx.Client(), tenantID, "purchase_order", po.ID, "inventory.purchase_order.created", payload); err != nil {
		return nil, fmt.Errorf("write purchase order event: %w", err)
	}
	return po, nil
}

// stockCovers reports whether the warehouse holds every line's quantity right now. A line that is
// not a stock item is never covered.
func (h *InventoryExtrasHandler) stockCovers(ctx context.Context, tenantID, warehouseID uuid.UUID, lines []*ent.RequisitionLine) bool {
	need := map[uuid.UUID]float64{}
	for _, l := range lines {
		if l.ItemType != entreqline.ItemTypeInventory || l.ItemID == nil {
			return false
		}
		need[*l.ItemID] += requisitionLineQty(l)
	}
	for itemID, qty := range need {
		available, err := h.availableAt(ctx, tenantID, itemID, warehouseID)
		if err != nil || available+requisitionQtyTolerance < qty {
			return false
		}
	}
	return len(need) > 0
}

// warehouseOfBranch matches the warehouse a requisition names as its branch. The stored id is the
// outlet's, or the warehouse's own when that warehouse is shared and belongs to no outlet.
func warehouseOfBranch(id uuid.UUID) predicate.Warehouse {
	return entwarehouse.Or(entwarehouse.OutletID(id), entwarehouse.ID(id))
}

// resolveDeliveryWarehouse picks a warehouse to receive an auto-PO into: the
// requisition outlet's warehouse first, then the tenant default, then any active
// warehouse. Returns uuid.Nil when the tenant has no warehouse.
func (h *InventoryExtrasHandler) resolveDeliveryWarehouse(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) uuid.UUID {
	base := h.orm.Warehouse.Query().Where(entwarehouse.TenantID(tenantID), entwarehouse.IsActive(true))
	if outletID != nil {
		if wh, err := base.Clone().Where(warehouseOfBranch(*outletID)).First(ctx); err == nil && wh != nil {
			return wh.ID
		}
	}
	if wh, err := base.Clone().Where(entwarehouse.IsDefault(true)).First(ctx); err == nil && wh != nil {
		return wh.ID
	}
	if wh, err := base.First(ctx); err == nil && wh != nil {
		return wh.ID
	}
	return uuid.Nil
}

// resolveLineItemID returns the inventory Item id to order for a requisition line.
// Inventory/external lines use their linked item_id; service lines resolve (find or
// create) a SERVICE-type Item from the service description. Returns ok=false when
// the line can't be placed on a PO (no item reference and no description).
func (h *InventoryExtrasHandler) resolveLineItemID(ctx context.Context, tenantID uuid.UUID, l *ent.RequisitionLine) (uuid.UUID, bool) {
	if l.ItemID != nil {
		return *l.ItemID, true
	}
	if l.ItemType == entreqline.ItemTypeService {
		name := l.ServiceDescription
		if name == "" {
			name = l.Description
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return uuid.Nil, false
		}
		return h.findOrCreateServiceItem(ctx, tenantID, name)
	}
	return uuid.Nil, false
}

// resolveLineSupplier resolves the vendor for a line: the line's own supplier_id,
// else the ordered item's preferred supplier. Returns uuid.Nil when neither is set.
func (h *InventoryExtrasHandler) resolveLineSupplier(ctx context.Context, tenantID uuid.UUID, l *ent.RequisitionLine, itemID uuid.UUID) uuid.UUID {
	if l.SupplierID != nil {
		return *l.SupplierID
	}
	if it, err := h.orm.Item.Get(ctx, itemID); err == nil && it.TenantID == tenantID && it.PreferredSupplierID != nil {
		return *it.PreferredSupplierID
	}
	return uuid.Nil
}

// findOrCreateServiceItem returns a SERVICE-type Item id matching name, creating one
// when none exists so a service engagement can be represented as a PO line.
func (h *InventoryExtrasHandler) findOrCreateServiceItem(ctx context.Context, tenantID uuid.UUID, name string) (uuid.UUID, bool) {
	if it, err := h.orm.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.TypeEQ(entitem.TypeSERVICE), entitem.NameEqualFold(name)).
		First(ctx); err == nil && it != nil {
		return it.ID, true
	}
	sku := "SVC-" + strings.ToUpper(uuid.New().String()[:8])
	it, err := h.orm.Item.Create().
		SetTenantID(tenantID).
		SetSku(sku).
		SetName(name).
		SetType(entitem.TypeSERVICE).
		SetIsActive(true).
		Save(ctx)
	if err != nil {
		h.log.Warn("auto-PO: create service item failed", zap.Error(err), zap.String("name", name))
		return uuid.Nil, false
	}
	return it.ID, true
}
