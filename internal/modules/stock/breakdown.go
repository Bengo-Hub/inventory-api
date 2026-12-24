package stock

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
	"github.com/bengobox/inventory-service/internal/modules/breakbulk"
)

// BreakdownRequest converts bulk parent units into retail child units.
type BreakdownRequest struct {
	ParentSKU        string    `json:"parent_sku"`
	ChildSKU         string    `json:"child_sku"`
	WarehouseID      uuid.UUID `json:"warehouse_id,omitempty"`
	ParentQuantity   float64   `json:"parent_quantity"`
	ConversionFactor float64   `json:"conversion_factor"`
	ChildQuantity    float64   `json:"child_quantity,omitempty"` // derived from conversion_factor when omitted
	CostAllocated    *float64  `json:"cost_allocated,omitempty"`
	Reference        string    `json:"reference,omitempty"`
	Notes            string    `json:"notes,omitempty"`
	CreatedBy        uuid.UUID `json:"created_by,omitempty"`
}

// BreakdownResponse is the result of a stock breakdown.
type BreakdownResponse struct {
	ID             uuid.UUID `json:"id"`
	ParentSKU      string    `json:"parent_sku"`
	ChildSKU       string    `json:"child_sku"`
	ParentQuantity float64   `json:"parent_quantity"`
	ChildQuantity  float64   `json:"child_quantity"`
	ParentOnHand   float64   `json:"parent_on_hand"`
	ChildOnHand    float64   `json:"child_on_hand"`
	CostAllocated  float64   `json:"cost_allocated"`
	Auto           bool      `json:"auto,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// Breakdown atomically converts bulk parent units into retail child units: it decrements the
// parent SKU balance, increments the child SKU balance, moves the cost (see breakdownTx), writes
// both audit adjustments and a StockBreakdown header, and publishes inventory.stock.broken_down.
// This is NOT BOM production.
func (s *Service) Breakdown(ctx context.Context, tenantID uuid.UUID, req BreakdownRequest) (*BreakdownResponse, error) {
	if req.ParentSKU == "" || req.ChildSKU == "" {
		return nil, fmt.Errorf("stock: parent_sku and child_sku are required")
	}
	if req.ParentSKU == req.ChildSKU {
		return nil, fmt.Errorf("stock: parent and child SKU must differ")
	}
	if req.ParentQuantity <= 0 {
		return nil, fmt.Errorf("stock: parent_quantity must be positive")
	}
	childQty := req.ChildQuantity
	if childQty <= 0 {
		if req.ConversionFactor <= 0 {
			return nil, fmt.Errorf("stock: provide child_quantity or a positive conversion_factor")
		}
		childQty = req.ParentQuantity * req.ConversionFactor
	}

	whID, err := s.resolveWarehouseID(ctx, tenantID, req.WarehouseID)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	parentItem, err := tx.Item.Query().Where(item.TenantID(tenantID), item.Sku(req.ParentSKU)).WithUnits().Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: parent item not found: sku=%s: %w", req.ParentSKU, err)
	}
	childItem, err := tx.Item.Query().Where(item.TenantID(tenantID), item.Sku(req.ChildSKU)).Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: child item not found: sku=%s: %w", req.ChildSKU, err)
	}

	var resp *BreakdownResponse
	resp, err = s.breakdownTx(ctx, tx, tenantID, breakdownInput{
		parent: parentItem, child: childItem, warehouseID: whID,
		parentQty: req.ParentQuantity, childQty: childQty, conversion: req.ConversionFactor,
		costAllocated: req.CostAllocated, reference: req.Reference, notes: req.Notes, createdBy: req.CreatedBy,
	})
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("stock: commit breakdown: %w", err)
	}
	return resp, nil
}

// breakdownInput is one opening of packs inside the caller's transaction.
type breakdownInput struct {
	parent, child *ent.Item
	warehouseID   uuid.UUID
	parentQty     float64
	childQty      float64
	conversion    float64
	costAllocated *float64
	reference     string
	notes         string
	createdBy     uuid.UUID
	// auto marks an opening the sale path made on its own (auto break-bulk), not a person.
	auto    bool
	orderID uuid.UUID
}

// breakdownTx is the one breakdown implementation, shared by the manual endpoint and the sale
// path (autoOpenPacks), and runs inside the caller's transaction:
//
//   - the parent balance drops by parentQty (refused when the parent does not hold that many),
//     the child balance rises by childQty, both with the same atomic deltas a sale uses;
//   - the parent's cost layers are drawn in the tenant's costing order and their value lands on
//     the child as one layer, so the units sold out of the pack carry what the pack cost
//     (cost_allocated, when given, overrides the drawn value);
//   - both adjustments, the StockBreakdown header, the stock change cascades and the
//     inventory.stock.broken_down outbox event are written.
func (s *Service) breakdownTx(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, in breakdownInput) (*BreakdownResponse, error) {
	if in.parent == nil || in.child == nil || in.parentQty <= 0 || in.childQty <= 0 {
		return nil, fmt.Errorf("stock: breakdown needs a parent, a child and positive quantities")
	}
	conv := in.conversion
	if conv <= 0 {
		conv = in.childQty / in.parentQty
	}
	whID := in.warehouseID

	parentBal, err := tx.InventoryBalance.Query().Where(
		inventorybalance.TenantID(tenantID),
		inventorybalance.ItemID(in.parent.ID),
		inventorybalance.WarehouseID(whID),
	).First(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: no balance for parent sku=%s: %w", in.parent.Sku, err)
	}
	if parentBal.OnHand+1e-9 < in.parentQty {
		return nil, fmt.Errorf("stock: insufficient parent stock: have %.4f, need %.4f", parentBal.OnHand, in.parentQty)
	}

	childBal, err := tx.InventoryBalance.Query().Where(
		inventorybalance.TenantID(tenantID),
		inventorybalance.ItemID(in.child.ID),
		inventorybalance.WarehouseID(whID),
	).First(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			return nil, fmt.Errorf("stock: query child balance: %w", err)
		}
		childBal, err = tx.InventoryBalance.Create().
			SetTenantID(tenantID).SetItemID(in.child.ID).SetWarehouseID(whID).Save(ctx)
		if err != nil {
			return nil, fmt.Errorf("stock: init child balance: %w", err)
		}
	}

	// Atomic deltas (SET on_hand = on_hand + delta), the same as RecordConsumption, so a sale and
	// an opening racing on the same row compound instead of one overwriting the other. Postgres
	// holds the row lock to the end of this transaction; a parent that went short meanwhile is
	// caught on the value the update returns.
	updParent, err := tx.InventoryBalance.UpdateOneID(parentBal.ID).
		AddOnHand(-in.parentQty).AddAvailable(-in.parentQty).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: update parent balance: %w", err)
	}
	if updParent.OnHand < -1e-9 {
		return nil, fmt.Errorf("stock: insufficient parent stock: have %.4f, need %.4f", updParent.OnHand+in.parentQty, in.parentQty)
	}
	parentBefore := round4(updParent.OnHand + in.parentQty)
	parentAvailBefore := round4(updParent.Available + in.parentQty)
	parentAfter, parentAvail := round4(updParent.OnHand), round4(updParent.Available)
	if parentAfter != updParent.OnHand || parentAvail != updParent.Available {
		if _, err = tx.InventoryBalance.UpdateOneID(parentBal.ID).SetOnHand(parentAfter).SetAvailable(parentAvail).Save(ctx); err != nil {
			return nil, fmt.Errorf("stock: round parent balance: %w", err)
		}
	}
	// Real-time sync (POS/ordering catalog overrides, low-stock alerts, recipe cascades and the
	// stock.updated movement treasury mirrors to KRA) for the parent's decrement.
	s.EmitStockChangeCascade(ctx, tx, tenantID, in.parent.ID, whID, parentAvailBefore, parentAvail, "breakdown")

	updChild, err := tx.InventoryBalance.UpdateOneID(childBal.ID).
		AddOnHand(in.childQty).AddAvailable(in.childQty).Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: update child balance: %w", err)
	}
	childBefore := round4(updChild.OnHand - in.childQty)
	childAvailBefore := round4(updChild.Available - in.childQty)
	childAfter, childAvail := round4(updChild.OnHand), round4(updChild.Available)
	if childAfter != updChild.OnHand || childAvail != updChild.Available {
		if _, err = tx.InventoryBalance.UpdateOneID(childBal.ID).SetOnHand(childAfter).SetAvailable(childAvail).Save(ctx); err != nil {
			return nil, fmt.Errorf("stock: round child balance: %w", err)
		}
	}
	s.EmitStockChangeCascade(ctx, tx, tenantID, in.child.ID, whID, childAvailBefore, childAvail, "breakdown")

	bdID := uuid.New()
	ref := in.reference
	if ref == "" {
		ref = bdID.String()
	}
	now := time.Now()

	// Value conservation: what the opened packs cost leaves the parent's layers and arrives on the
	// child's. Units that only pay down a negative child balance (an earlier oversell) are not on
	// the shelf and get no layer, the same rule an upward adjustment follows.
	value := s.drawBreakdownValue(ctx, tx, tenantID, in.parent, whID, in.parentQty)
	if in.costAllocated != nil && *in.costAllocated >= 0 {
		value = *in.costAllocated
	}
	value = round4(value)
	if gain := positiveGain(childBefore, childAfter); gain > 0 {
		unitCost := round4(value / in.childQty)
		if _, err = AddCostLayer(ctx, tx, tenantID, CostLayerIn{
			ItemID: in.child.ID, WarehouseID: whID, LotNumber: "BRK-" + bdID.String(),
			Quantity: gain, UnitCost: &unitCost, ReceivedAt: now, SupplierReference: "breakdown",
		}); err != nil {
			return nil, err
		}
	}

	parentNote, childNote := "breakdown: parent consumed", "breakdown: child produced"
	if in.auto {
		parentNote = fmt.Sprintf("auto break-bulk: %s pack(s) opened for a sale", trimQty(in.parentQty))
		childNote = fmt.Sprintf("auto break-bulk: %s loose from %s pack(s) of %s", trimQty(in.childQty), trimQty(in.parentQty), in.parent.Sku)
	}
	if _, err = tx.StockAdjustment.Create().
		SetTenantID(tenantID).SetItemID(in.parent.ID).SetWarehouseID(whID).
		SetQuantityBefore(parentBefore).SetQuantityChange(-in.parentQty).SetQuantityAfter(parentAfter).
		SetReason(stockadjustment.ReasonOther).SetReference(ref).SetNotes(parentNote).
		SetAdjustedBy(in.createdBy).SetAdjustedAt(now).Save(ctx); err != nil {
		return nil, fmt.Errorf("stock: parent adjustment: %w", err)
	}
	if _, err = tx.StockAdjustment.Create().
		SetTenantID(tenantID).SetItemID(in.child.ID).SetWarehouseID(whID).
		SetQuantityBefore(childBefore).SetQuantityChange(in.childQty).SetQuantityAfter(childAfter).
		SetReason(stockadjustment.ReasonOther).SetReference(ref).SetNotes(childNote).
		SetAdjustedBy(in.createdBy).SetAdjustedAt(now).Save(ctx); err != nil {
		return nil, fmt.Errorf("stock: child adjustment: %w", err)
	}

	bdBuilder := tx.StockBreakdown.Create().
		SetID(bdID).SetTenantID(tenantID).
		SetParentItemID(in.parent.ID).SetParentSku(in.parent.Sku).
		SetChildItemID(in.child.ID).SetChildSku(in.child.Sku).
		SetWarehouseID(whID).
		SetParentQuantity(in.parentQty).SetChildQuantity(in.childQty).SetConversionFactor(conv).
		SetCostAllocated(value)
	if in.reference != "" {
		bdBuilder.SetReference(in.reference)
	}
	notes := in.notes
	if notes == "" && in.auto {
		notes = parentNote
	}
	if notes != "" {
		bdBuilder.SetNotes(notes)
	}
	if in.createdBy != uuid.Nil {
		bdBuilder.SetCreatedBy(in.createdBy)
	}
	if _, err = bdBuilder.Save(ctx); err != nil {
		return nil, fmt.Errorf("stock: create breakdown: %w", err)
	}

	payload := map[string]any{
		"tenant_id":         tenantID.String(),
		"breakdown_id":      bdID.String(),
		"parent_sku":        in.parent.Sku,
		"child_sku":         in.child.Sku,
		"warehouse_id":      whID.String(),
		"parent_quantity":   in.parentQty,
		"child_quantity":    in.childQty,
		"conversion_factor": conv,
		"cost_allocated":    value,
		"reference":         ref,
		"auto":              in.auto,
	}
	if in.orderID != uuid.Nil {
		payload["order_id"] = in.orderID.String()
	}
	s.writeOutboxEvent(ctx, tx, tenantID, in.parent.ID, "inventory", "stock.broken_down", payload)

	return &BreakdownResponse{
		ID: bdID, ParentSKU: in.parent.Sku, ChildSKU: in.child.Sku,
		ParentQuantity: in.parentQty, ChildQuantity: in.childQty,
		ParentOnHand: parentAfter, ChildOnHand: childAfter, CostAllocated: value,
		Auto: in.auto, CreatedAt: now,
	}, nil
}

// drawBreakdownValue draws qty of the parent's cost layers in the tenant's costing order and
// returns what they cost; any part the layers do not cover is valued at the parent's standard
// cost, the same fallback a sale uses.
func (s *Service) drawBreakdownValue(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, parent *ent.Item, warehouseID uuid.UUID, qty float64) float64 {
	std := itemCostPrice(parent)
	var value, drawn float64
	for _, lot := range s.consumeLots(ctx, tx, tenantID, parent.ID, warehouseID, qty, s.costingMethod(ctx, tenantID)) {
		cost := std
		if lot.UnitCost != nil {
			cost = *lot.UnitCost
		}
		value += lot.QtyTaken * cost
		drawn += lot.QtyTaken
	}
	if rest := round4(qty - drawn); rest > 0 {
		value += rest * std
	}
	return value
}

// autoOpenPacks opens sealed packs of the loose item itm when a consumption of qty would take
// more than its loose stock holds (auto break-bulk). It opens enough whole packs to cover the
// shortfall, never more than the packs on hand, through the same breakdownTx a person uses, in
// the consumption's own transaction: a redelivered sale is refused by its idempotency key before
// reaching here, and a rolled back one takes its openings with it. Anything the packs cannot
// cover oversells as before, since stock never blocks a sale.
//
// It opens nothing when the tenant switched auto break-bulk off, the item has no link, or the
// pack holds no stock here; those are not errors. Only a failed write is returned.
func (s *Service) autoOpenPacks(ctx context.Context, tx *ent.Tx, tenantID, warehouseID uuid.UUID, itm *ent.Item, looseOnHand, qty float64, settings map[string]any, orderID uuid.UUID, orderNumber string) (*BreakdownResponse, error) {
	link, ok := breakbulk.Read(itm.Metadata)
	if !ok || !breakbulk.Enabled(settings) {
		return nil, nil
	}
	if breakbulk.PacksToOpen(qty, looseOnHand, link.UnitsPerParent, 1) == 0 {
		return nil, nil // loose stock covers it; skip the pack lookups
	}
	pq := tx.Item.Query().Where(item.TenantID(tenantID), item.IDNEQ(itm.ID)).WithUnits()
	if link.ParentItemID != uuid.Nil {
		pq = pq.Where(item.ID(link.ParentItemID))
	} else {
		pq = pq.Where(item.Sku(link.ParentSKU))
	}
	parent, err := pq.First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			s.log.Warn("auto break-bulk: pack item not found, nothing opened",
				zap.String("tenant_id", tenantID.String()), zap.String("sku", itm.Sku), zap.String("parent_sku", link.ParentSKU))
			return nil, nil
		}
		return nil, fmt.Errorf("stock: auto break-bulk: load pack: %w", err)
	}
	if holdsNoStock(parent) {
		return nil, nil
	}
	parentBal, err := tx.InventoryBalance.Query().Where(
		inventorybalance.TenantID(tenantID),
		inventorybalance.ItemID(parent.ID),
		inventorybalance.WarehouseID(warehouseID),
	).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stock: auto break-bulk: pack balance: %w", err)
	}
	packs := breakbulk.PacksToOpen(qty, looseOnHand, link.UnitsPerParent, parentBal.OnHand)
	if packs <= 0 {
		return nil, nil
	}
	sale := orderNumber
	if sale == "" && orderID != uuid.Nil {
		sale = orderID.String()
	}
	ref := "auto:sale"
	if sale != "" {
		ref = "auto:sale-" + sale
	}
	resp, err := s.breakdownTx(ctx, tx, tenantID, breakdownInput{
		parent: parent, child: itm, warehouseID: warehouseID,
		parentQty: packs, childQty: round4(packs * link.UnitsPerParent), conversion: link.UnitsPerParent,
		reference: ref, auto: true, orderID: orderID,
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("auto break-bulk: packs opened for a sale",
		zap.String("tenant_id", tenantID.String()), zap.String("sku", itm.Sku), zap.String("parent_sku", parent.Sku),
		zap.Float64("packs", packs), zap.String("reference", ref))
	return resp, nil
}

// trimQty prints a quantity without trailing zeros (2, 1.5).
func trimQty(v float64) string {
	return fmt.Sprintf("%g", round4(v))
}
