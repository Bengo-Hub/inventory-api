package stock

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/modules/units"
)

// consumptionLineInput carries everything needed to persist one ConsumptionLine row and
// fold it into the day-grain rollup, gathered by RecordConsumption while it already has
// the item/balance/cost context in hand — see explodedIngredient.RecipeID/RecipeSKU in
// bom.go for where the recipe attribution this restores originally comes from.
type consumptionLineInput struct {
	consumptionID    uuid.UUID
	orderID          uuid.UUID
	warehouseID      uuid.UUID
	outletID         *uuid.UUID
	recipeID         uuid.UUID // uuid.Nil when the ingredient was sold directly (no recipe)
	recipeSKU        string
	finishedItemSKU  string
	ingredientItemID uuid.UUID
	ingredientSKU    string
	quantity         float64
	unitCost         float64
	theoretical      bool
	reason           string
	consumedAt       time.Time
	// orderNumber/customerName/customerPhone/servedByUserID/servedByName denormalize the
	// triggering sale's own identity onto the line — see ConsumptionLine schema doc comment.
	// Empty/nil on non-sale reasons (e.g. ordering-backend consumption with no POS order).
	// crmContactID is the buyer's CRM contact for a linked sale. Only the id is stored; the
	// stock-history ledger reads the name from marketflow-api when it renders the row.
	orderNumber    string
	customerName   string
	customerPhone  string
	crmContactID   *uuid.UUID
	servedByUserID *uuid.UUID
	servedByName   string
	// Lot traceability (pharmacy DAWA use-case) — set when this line was drawn from a
	// specific InventoryLot via consumeLots. Nil for wavg-costed items.
	lotID      *uuid.UUID
	lotNumber  string
	expiryDate *time.Time
	// skipRollup keeps the line out of ItemConsumptionDaily. Set for a direct return restock of
	// a sale that never consumed stock here: nothing was used, so usage must not go negative.
	skipRollup bool
}

// recordConsumptionLine persists a normalized ConsumptionLine row and folds it into the
// same day's ItemConsumptionDaily rollup — both inside the caller's transaction, so the
// ingredient utilization report is exactly as fresh as the balance update it accompanies.
// Best-effort: a failure here is logged, never propagated — this is report data, the sale
// itself already succeeded via the balance/Consumption writes RecordConsumption already did.
func (s *Service) recordConsumptionLine(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, in consumptionLineInput) {
	totalCost := round4(in.quantity * in.unitCost)

	create := tx.ConsumptionLine.Create().
		SetTenantID(tenantID).
		SetConsumptionID(in.consumptionID).
		SetOrderID(in.orderID).
		SetWarehouseID(in.warehouseID).
		SetFinishedItemSku(in.finishedItemSKU).
		SetIngredientItemID(in.ingredientItemID).
		SetIngredientSku(in.ingredientSKU).
		SetQuantity(in.quantity).
		SetUnitCost(in.unitCost).
		SetTotalCost(totalCost).
		SetTheoretical(in.theoretical).
		SetConsumedAt(in.consumedAt)

	if in.orderNumber != "" {
		create.SetOrderNumber(in.orderNumber)
	}
	if in.customerName != "" {
		create.SetCustomerName(in.customerName)
	}
	if in.customerPhone != "" {
		create.SetCustomerPhone(in.customerPhone)
	}
	create.SetNillableCrmContactID(in.crmContactID)
	if in.servedByUserID != nil {
		create.SetServedByUserID(*in.servedByUserID)
	}
	if in.servedByName != "" {
		create.SetServedByName(in.servedByName)
	}

	if in.outletID != nil {
		create.SetOutletID(*in.outletID)
	}
	if in.recipeID != uuid.Nil {
		create.SetRecipeID(in.recipeID)
	}
	if in.recipeSKU != "" {
		create.SetRecipeSku(in.recipeSKU)
	}
	if in.reason != "" {
		create.SetReason(in.reason)
	}
	if in.lotID != nil {
		create.SetLotID(*in.lotID)
	}
	if in.lotNumber != "" {
		create.SetLotNumber(in.lotNumber)
	}
	if in.expiryDate != nil {
		create.SetExpiryDate(*in.expiryDate)
	}

	if _, err := create.Save(ctx); err != nil {
		s.log.Warn("consumption line: persist failed (report data only, sale unaffected)",
			zap.String("ingredient_sku", in.ingredientSKU), zap.Error(err))
		return
	}

	if in.skipRollup {
		return
	}
	s.upsertDailyRollup(ctx, tx, tenantID, in, totalCost)
}

// upsertDailyRollup increments (or creates) today's ItemConsumptionDaily bucket for this
// (warehouse, item, recipe) combination. The rollup is a query accelerator, never the
// source of truth — ConsumptionLine is — so a failure here must not fail the sale.
func (s *Service) upsertDailyRollup(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, in consumptionLineInput, totalCost float64) {
	bucket := in.consumedAt.UTC().Truncate(24 * time.Hour)

	create := tx.ItemConsumptionDaily.Create().
		SetTenantID(tenantID).
		SetWarehouseID(in.warehouseID).
		SetItemID(in.ingredientItemID).
		SetItemSku(in.ingredientSKU).
		SetRecipeID(in.recipeID).
		SetRecipeSku(in.recipeSKU).
		SetBucketDate(bucket).
		SetQuantity(in.quantity).
		SetTotalCost(totalCost)
	if in.outletID != nil {
		create.SetOutletID(*in.outletID)
	}

	err := create.
		OnConflictColumns("tenant_id", "warehouse_id", "item_id", "recipe_id", "bucket_date").
		Update(func(u *ent.ItemConsumptionDailyUpsert) {
			u.AddQuantity(in.quantity)
			u.AddTotalCost(totalCost)
			u.SetUpdatedAt(time.Now())
		}).
		Exec(ctx)
	if err != nil {
		s.log.Warn("consumption daily rollup: upsert failed (report data only, sale unaffected)",
			zap.String("ingredient_sku", in.ingredientSKU), zap.Error(err))
	}
}

// itemCostPrice is the item's cost per STOCK (base) unit, the single figure every valuation in
// this module multiplies base-unit quantities by, using the item's loaded unit edge (see
// itemCostPerStockUnit). Nil cost (never priced, e.g. a non-billable accompaniment) is 0.
func itemCostPrice(itm *ent.Item) float64 {
	unit := ""
	if itm != nil && itm.Edges.Units != nil {
		unit = itm.Edges.Units.Abbreviation
	}
	return itemCostPerStockUnit(itm, unit)
}

// itemCostPerStockUnit applies units.CostPerBaseUnit: a measure-stocked item whose cost_price is
// clearly per PURCHASE unit (KES 350 per kg on a gram item) is valued at its per-base-unit cost,
// so items saved before the items-service guard can no longer value stock 1000x too high.
func itemCostPerStockUnit(itm *ent.Item, stockUnit string) float64 {
	if itm == nil || itm.CostPrice == nil {
		return 0
	}
	return units.CostPerBaseUnit(*itm.CostPrice, itm.PurchasePrice, itm.PurchasePackSize, itm.YieldPct, stockUnit)
}

// resolveOutletID parses the string outlet id already resolved by outletIDForWarehouse
// (cascade.go) into a *uuid.UUID, nil when unresolved — avoids duplicating the
// warehouse→outlet lookup that function already owns.
func (s *Service) resolveOutletID(ctx context.Context, tx *ent.Tx, warehouseID uuid.UUID) *uuid.UUID {
	str := s.outletIDForWarehouse(ctx, tx, warehouseID)
	if str == "" {
		return nil
	}
	if oid, err := uuid.Parse(str); err == nil {
		return &oid
	}
	return nil
}

// persistStockLevelEvent records a low/out/restocked transition so the ingredient
// utilization report can phase-band a consumption trend. Mirrors the outbox event
// checkAndPublishLowStock already publishes — same trigger, now also a queryable row.
func (s *Service) persistStockLevelEvent(ctx context.Context, tx *ent.Tx, tenantID, itemID, warehouseID uuid.UUID, outletID *uuid.UUID, eventType string, onHand float64, reorderLevel int) {
	create := tx.StockLevelEvent.Create().
		SetTenantID(tenantID).
		SetItemID(itemID).
		SetWarehouseID(warehouseID).
		SetOnHandAtEvent(onHand).
		SetReorderLevelAtEvent(float64(reorderLevel))
	switch eventType {
	case "low":
		create.SetEventType("low")
	case "out":
		create.SetEventType("out")
	case "restocked":
		create.SetEventType("restocked")
	default:
		return
	}
	if outletID != nil {
		create.SetOutletID(*outletID)
	}
	if _, err := create.Save(ctx); err != nil {
		s.log.Warn("stock level event: persist failed (report data only)",
			zap.String("item_id", itemID.String()), zap.String("event_type", eventType), zap.Error(err))
	}
}

// ItemCostPerStockUnit is the exported form of itemCostPrice for other modules (recipe costing):
// one rule for the cost of a stock unit everywhere, so a per-kg cost on a gram item can never
// be multiplied by grams. The item's units edge should be loaded.
func ItemCostPerStockUnit(itm *ent.Item) float64 {
	return itemCostPrice(itm)
}
