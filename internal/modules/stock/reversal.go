package stock

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	entconsumption "github.com/bengobox/inventory-service/internal/ent/consumption"
	entconsumptionline "github.com/bengobox/inventory-service/internal/ent/consumptionline"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/ent/item"
	entschema "github.com/bengobox/inventory-service/internal/ent/schema"
)

// reversalReason marks compensating consumption records so they are excluded from
// reversible-quantity math and from being reversed themselves.
const reversalReason = "reversal"

// ErrNoConsumptionRecorded means the order never consumed stock here (a service or voucher
// sale, a sale from before the tenant had inventory access, or a lost sale event).
// ErrNothingToReverse means every matching line was already reversed. Both texts are part of
// the S2S contract: pos-api's inventory client matches them in the 422 body.
var (
	ErrNoConsumptionRecorded = errors.New("no consumption recorded")
	ErrNothingToReverse      = errors.New("nothing left to reverse")
)

// ReverseConsumptionItem selects one sale-line SKU to reverse. Quantity is the sale-line
// quantity being reversed and OfQuantity the total quantity of that SKU originally sold on
// the order — the ratio scales the recorded ingredient consumption (e.g. reversing 1 of 2
// plates reverses half of each ingredient line). OfQuantity <= 0 means the full ratio (1).
type ReverseConsumptionItem struct {
	SKU        string  `json:"sku"`
	Quantity   float64 `json:"quantity"`
	OfQuantity float64 `json:"of_quantity,omitempty"`
}

// ReverseConsumptionRequest reverses (part of) an order's recorded stock consumption:
// actually-deducted quantities go back to the warehouse balance, the utilization report
// (consumption lines + daily rollups) is compensated with negative entries, and a
// compensating Consumption row keeps the whole operation idempotent + auditable.
// Empty Items reverses the entire order consumption.
type ReverseConsumptionRequest struct {
	OrderID uuid.UUID                `json:"order_id"`
	Items   []ReverseConsumptionItem `json:"items,omitempty"`
	Reason  string                   `json:"reason,omitempty"`
	// Kind says why the stock comes back: void (sale deleted or voided), edit (Edit Sale took
	// quantity off), return (customer return or exchange) or reversal (any other undo). Optional;
	// inferred from the idempotency key and reason when absent (see ReversalKind).
	Kind           string `json:"kind,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Reversal kinds stored on the compensating Consumption's metadata.
const (
	ReversalKindVoid     = "void"
	ReversalKindEdit     = "edit"
	ReversalKindReturn   = "return"
	ReversalKindReversal = "reversal"
)

// ReversalKind resolves why a reversal happened: the caller's explicit kind when valid, else the
// idempotency key prefix pos-api and the return flow use (pos-shred- is Delete Sale, pos-return-
// and pos-exchange- are customer returns), else the reason text pos-api writes ("Delete Sale",
// "Edit Sale"). Rows written before kinds were stored resolve the same way. Pure for tests.
func ReversalKind(kind, idempotencyKey, reason string) string {
	switch kind {
	case ReversalKindVoid, ReversalKindEdit, ReversalKindReturn, ReversalKindReversal:
		return kind
	}
	switch {
	case strings.HasPrefix(idempotencyKey, "pos-return-"), strings.HasPrefix(idempotencyKey, "pos-exchange-"):
		return ReversalKindReturn
	case strings.HasPrefix(idempotencyKey, "pos-shred-"):
		return ReversalKindVoid
	}
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "delete sale"):
		return ReversalKindVoid
	case strings.Contains(r, "edit sale"), strings.Contains(r, "sale_edit"):
		return ReversalKindEdit
	}
	return ReversalKindReversal
}

// soldSKU is the sale line a consumption line belongs to: the finished item, or the recipe on rows
// written before the finished item was stored. The recipe alone is not enough: chips served with a
// chicken carry the chips recipe but belong to the chicken, so returning a plate of chips sold on
// the same order must not give back the chicken's chips as well.
func soldSKU(finishedItemSKU, recipeSKU string) string {
	if finishedItemSKU != "" {
		return finishedItemSKU
	}
	return recipeSKU
}

// ReversedIngredient reports what one ingredient line's reversal actually did.
type ReversedIngredient struct {
	IngredientSKU string `json:"ingredient_sku"`
	RecipeSKU     string `json:"recipe_sku,omitempty"`
	// QuantityReversed is the utilization-report compensation (theoretical usage removed).
	QuantityReversed float64 `json:"quantity_reversed"`
	// StockReturned is what was actually added back on-hand — the deducted portion only
	// (shortfall/theoretical/unit-mismatch portions never left stock, so they never return).
	StockReturned float64 `json:"stock_returned"`
	CostReversed  float64 `json:"cost_reversed"`
	// WarehouseID is where the stock went back: the warehouse the sale originally drew it from.
	WarehouseID uuid.UUID `json:"warehouse_id"`
}

// ReverseConsumptionResponse summarizes a consumption reversal.
type ReverseConsumptionResponse struct {
	ID                uuid.UUID            `json:"id"`
	OrderID           uuid.UUID            `json:"order_id"`
	Status            string               `json:"status"`
	AlreadyProcessed  bool                 `json:"already_processed,omitempty"`
	TotalCostReversed float64              `json:"total_cost_reversed"`
	Ingredients       []ReversedIngredient `json:"ingredients"`
}

// ReverseConsumption reverses recorded consumption for an order (whole or per sale-line SKU).
// It is the stock-side counterpart of a POS sale reversal: RecordConsumption deducted BOM
// ingredients net of shortfall, so the reversal returns exactly the deducted portion and
// compensates the utilization records for the full theoretical portion — mirroring what a
// manual repair would do, but idempotent (unique idempotency_key on the compensating
// Consumption row) and capped so repeated calls can never over-return stock.
func (s *Service) ReverseConsumption(ctx context.Context, tenantID uuid.UUID, req ReverseConsumptionRequest) (*ReverseConsumptionResponse, error) {
	if req.OrderID == uuid.Nil {
		return nil, fmt.Errorf("stock: reverse consumption: order_id required")
	}

	// Idempotent replay: the compensating Consumption row carries the caller's key.
	if req.IdempotencyKey != "" {
		existing, err := s.client.Consumption.Query().
			Where(entconsumption.IdempotencyKeyEQ(req.IdempotencyKey)).
			First(ctx)
		if err == nil {
			return &ReverseConsumptionResponse{
				ID:               existing.ID,
				OrderID:          existing.OrderID,
				Status:           existing.Status,
				AlreadyProcessed: true,
			}, nil
		}
	}

	// Original (non-reversal) consumptions for the order, and their per-recipe lines.
	originals, err := s.client.Consumption.Query().
		Where(
			entconsumption.TenantID(tenantID),
			entconsumption.OrderID(req.OrderID),
			entconsumption.ReasonNEQ(reversalReason),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: reverse consumption: load consumptions: %w", err)
	}
	if len(originals) == 0 {
		return nil, fmt.Errorf("stock: reverse consumption: %w for order %s", ErrNoConsumptionRecorded, req.OrderID)
	}

	allLines, err := s.client.ConsumptionLine.Query().
		Where(
			entconsumptionline.TenantID(tenantID),
			entconsumptionline.OrderID(req.OrderID),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: reverse consumption: load lines: %w", err)
	}

	// Split original vs prior compensating lines; prior reversals cap what remains reversible.
	var origLines []*ent.ConsumptionLine
	// Keyed by sold item, recipe and ingredient, so the chips served with a dish and the chips sold
	// on their own never share a budget.
	reversedSoFar := map[string]float64{} // |Σ negative qty|
	lineKey := func(l *ent.ConsumptionLine) string {
		return soldSKU(l.FinishedItemSku, l.RecipeSku) + "|" + l.RecipeSku + "|" + l.IngredientSku
	}
	for _, l := range allLines {
		if l.Reason == reversalReason || l.Quantity < 0 {
			reversedSoFar[lineKey(l)] += math.Abs(l.Quantity)
			continue
		}
		origLines = append(origLines, l)
	}
	// The TRUE reversal ceiling for a key is the sum of EVERY original line sharing it, not any
	// one row's own Quantity — a SKU can appear on more than one ConsumptionLine for the same
	// order (a repeated sale line, or an Edit-Sale increase that recorded a SECOND consumption
	// row for a SKU already on the order). The loop below still caps each row's own reverseQty
	// against `remaining` (this key's shared budget), which correctly divides it across however
	// many rows share the key — but comparing against `l.Quantity` (this row's own total)
	// instead of the shared budget let one row's reversal inflate reversedSoFar past a SECOND
	// row's own quantity, silently skipping it — a systematic under-return of stock. Confirmed
	// by a worked example: line A qty=5, line B qty=2 (same key), reversing 2-of-7 total should
	// return exactly 2 (1.43 from A + 0.57 from B); the old per-row cap returned only 1.43,
	// dropping line B's share entirely.
	keyTotalQty := map[string]float64{}
	for _, l := range origLines {
		keyTotalQty[lineKey(l)] += l.Quantity
	}

	// Ratio per sale-line SKU (see soldSKU). Empty Items = reverse everything (ratio 1 for all
	// lines).
	ratioFor := func(l *ent.ConsumptionLine) float64 {
		if len(req.Items) == 0 {
			return 1
		}
		for _, it := range req.Items {
			if it.SKU != soldSKU(l.FinishedItemSku, l.RecipeSku) {
				continue
			}
			if it.OfQuantity <= 0 || it.Quantity >= it.OfQuantity {
				return 1
			}
			return it.Quantity / it.OfQuantity
		}
		return 0
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("stock: reverse consumption: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	reason := req.Reason
	if reason == "" {
		reason = "sale reversal"
	}
	now := time.Now()
	reversalID := uuid.New()
	var (
		results       []ReversedIngredient
		totalCost     float64
		compensations []entschema.ConsumptionItemJSON
		restoredItems = map[uuid.UUID]bool{}
	)

	for _, l := range origLines {
		ratio := ratioFor(l)
		if ratio <= 0 || l.Quantity <= 0 {
			continue
		}
		lineWarehouseID := uuid.Nil
		if l.WarehouseID != nil {
			lineWarehouseID = *l.WarehouseID
		}
		lineRecipeID := uuid.Nil
		if l.RecipeID != nil {
			lineRecipeID = *l.RecipeID
		}

		key := lineKey(l)
		reverseQty := capReverseQty(l.Quantity, ratio, keyTotalQty[key], reversedSoFar[key])
		if reverseQty <= 0 {
			continue
		}
		reversedSoFar[key] += reverseQty

		// Stock moves for the FULL reversed quantity, matching what RecordConsumption/
		// ConsumeReservation actually subtracted: on_hand is decremented by the whole requested
		// amount up front (letting the balance go negative rather than flooring at a
		// partially-covered figure — see [[oversell-negative-stock-settlement]]), so undoing an
		// order must symmetrically add the whole amount back, including the shortfall portion —
		// voiding cancels the debt for whatever was merely promised too, since nobody is waiting
		// on that promise anymore. Only a genuinely theoretical line (never touched real stock in
		// either direction, e.g. a non-depleting item) returns nothing.
		stockReturn := reverseQty
		if l.Theoretical {
			stockReturn = 0
		}

		if stockReturn > 0 {
			itm, ierr := tx.Item.Query().
				Where(item.TenantID(tenantID), item.Sku(l.IngredientSku)).
				Only(ctx)
			if ierr != nil {
				s.log.Warn("consumption reversal: ingredient item missing — utilization compensated, no stock returned",
					zap.String("sku", l.IngredientSku), zap.Error(ierr))
				stockReturn = 0
			} else {
				bal, berr := tx.InventoryBalance.Query().
					Where(
						inventorybalance.TenantID(tenantID),
						inventorybalance.ItemID(itm.ID),
						inventorybalance.WarehouseID(lineWarehouseID),
					).
					First(ctx)
				switch {
				case berr == nil:
					beforeAvail := bal.Available
					afterAvail := bal.Available + stockReturn
					if _, uerr := tx.InventoryBalance.UpdateOne(bal).
						SetOnHand(bal.OnHand + stockReturn).
						SetAvailable(afterAvail).
						Save(ctx); uerr != nil {
						err = fmt.Errorf("stock: reverse consumption: restore balance sku=%s: %w", l.IngredientSku, uerr)
						return nil, err
					}
					// Sold-out menu items whose missing ingredient just came back must
					// resurface — same cascade the restock/adjustment paths run. Routed through
					// EmitStockChangeCascade (not a standalone cascadeIngredientRestocked call)
					// so this ALSO publishes stock.updated, keeping ordering's quantity-aware
					// catalog projection in sync — a gap found auditing this exact class of bug.
					// An ingredient coming back is "consumption_reversal", the mirror of its
					// "consumption" event. The sold item itself coming back is "sale_reversal":
					// its refund or credit note already reports it to KRA, so treasury skips it.
					reason := "consumption_reversal"
					if !isRecipeComponent(l.IngredientSku, l.FinishedItemSku) {
						reason = "sale_reversal"
					}
					s.EmitStockChangeCascade(ctx, tx, tenantID, itm.ID, lineWarehouseID, beforeAvail, afterAvail, reason)
					// The returned units go back into the layer they left, at the line's cost.
					// Restoring only the balance left them uncosted, so their next sale fell back
					// to the item's standard cost.
					if lerr := restoreLineLayer(ctx, tx, tenantID, l, lineWarehouseID, stockReturn); lerr != nil {
						err = fmt.Errorf("stock: reverse consumption: restore cost layer sku=%s: %w", l.IngredientSku, lerr)
						return nil, err
					}
					if l.LotID != nil {
						restoredItems[itm.ID] = true
					}
				case ent.IsNotFound(berr):
					s.log.Warn("consumption reversal: no balance row — utilization compensated, no stock returned",
						zap.String("sku", l.IngredientSku))
					stockReturn = 0
				default:
					err = fmt.Errorf("stock: reverse consumption: query balance sku=%s: %w", l.IngredientSku, berr)
					return nil, err
				}
			}
		}

		// Negative compensating utilization line + daily-rollup decrement (same helpers the
		// forward path uses, so reports always net correctly).
		costReversed := round4(reverseQty * l.UnitCost)
		s.recordConsumptionLine(ctx, tx, tenantID, consumptionLineInput{
			consumptionID:    reversalID,
			orderID:          req.OrderID,
			orderNumber:      l.OrderNumber,
			customerName:     l.CustomerName,
			customerPhone:    l.CustomerPhone,
			crmContactID:     l.CrmContactID,
			servedByUserID:   l.ServedByUserID,
			servedByName:     l.ServedByName,
			warehouseID:      lineWarehouseID,
			outletID:         l.OutletID,
			recipeID:         lineRecipeID,
			recipeSKU:        l.RecipeSku,
			finishedItemSKU:  l.FinishedItemSku,
			ingredientItemID: l.IngredientItemID,
			ingredientSKU:    l.IngredientSku,
			quantity:         -reverseQty,
			unitCost:         l.UnitCost,
			theoretical:      l.Theoretical,
			reason:           reversalReason,
			consumedAt:       now,
		})

		totalCost += costReversed
		compensations = append(compensations, entschema.ConsumptionItemJSON{
			SKU:      l.IngredientSku,
			Quantity: -reverseQty,
		})
		results = append(results, ReversedIngredient{
			IngredientSKU:    l.IngredientSku,
			RecipeSKU:        l.RecipeSku,
			QuantityReversed: reverseQty,
			StockReturned:    stockReturn,
			CostReversed:     costReversed,
			WarehouseID:      lineWarehouseID,
		})
	}

	if len(results) == 0 {
		_ = tx.Rollback()
		return nil, fmt.Errorf("stock: reverse consumption: %w for order %s (already reversed or no matching lines)", ErrNothingToReverse, req.OrderID)
	}
	// Units came back at the cost the sale charged, which can differ from today's running
	// average, so a wavg tenant's open layers reblend once per item.
	for itemID := range restoredItems {
		s.reblendWavg(ctx, tx, tenantID, itemID, "consumption_reversal")
	}

	builder := tx.Consumption.Create().
		SetID(reversalID).
		SetTenantID(tenantID).
		SetOrderID(req.OrderID).
		SetItems(compensations).
		SetReason(reversalReason).
		SetStatus("processed").
		SetProcessedAt(now).
		SetMetadata(map[string]any{
			"kind":   ReversalKind(req.Kind, req.IdempotencyKey, reason),
			"reason": reason,
		})
	if wh := originals[0].WarehouseID; wh != nil {
		builder.SetWarehouseID(*wh)
	}
	if req.IdempotencyKey != "" {
		builder.SetIdempotencyKey(req.IdempotencyKey)
	}
	if _, err = builder.Save(ctx); err != nil {
		return nil, fmt.Errorf("stock: reverse consumption: create compensating record: %w", err)
	}

	s.writeOutboxEvent(ctx, tx, tenantID, reversalID, "inventory", "stock.consumption_reversed", map[string]any{
		"order_id":            req.OrderID.String(),
		"reversed_at":         now.UTC().Format(time.RFC3339),
		"lines_count":         len(results),
		"total_cost_reversed": round4(totalCost),
		"reason":              reason,
	})

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("stock: reverse consumption: commit: %w", err)
	}

	s.log.Info("consumption reversed",
		zap.String("reversal_id", reversalID.String()),
		zap.String("order_id", req.OrderID.String()),
		zap.Int("lines", len(results)),
		zap.Float64("cost_reversed", round4(totalCost)),
	)

	return &ReverseConsumptionResponse{
		ID:                reversalID,
		OrderID:           req.OrderID,
		Status:            "processed",
		TotalCostReversed: round4(totalCost),
		Ingredients:       results,
	}, nil
}

// capReverseQty computes how much of ONE ConsumptionLine's quantity to reverse, given its own
// ratio (the sale-line proportion being reversed) and the shared key's total original quantity
// vs. what's already been reversed under that key (from prior calls, and — as this same
// function is called again for each later row sharing the key within a single
// ReverseConsumption call — from earlier rows processed in this same pass too). The ceiling is
// keyTotalQty (the SUM of every ConsumptionLine sharing this recipeSKU|ingredientSKU key), never
// this one line's own Quantity.
//
// Extracted as a pure function (no ent/DB types) specifically so this capping math is
// unit-testable without a database — this package has no ent test harness today. It fixes a
// real, confirmed-live bug: a SKU can appear on more than one ConsumptionLine for the same order
// (a repeated sale line, or an Edit-Sale increase that recorded a SECOND consumption row for a
// SKU already on the order). Capping against `lineQty` (that one row's own total) instead of the
// shared key budget let the FIRST such row's reversal inflate `reversedSoFarForKey` past the
// SECOND row's own quantity, silently dropping its share — a systematic under-return of stock
// (never an over-return). Worked example: line A qty=5, line B qty=2 (same key), reversing 2-of-7
// total should return exactly 2 (1.43 from A + 0.57 from B); the old per-row cap returned only
// 1.43, dropping line B's share entirely.
func capReverseQty(lineQty, ratio, keyTotalQty, reversedSoFarForKey float64) float64 {
	if ratio <= 0 || lineQty <= 0 {
		return 0
	}
	remaining := keyTotalQty - reversedSoFarForKey
	if remaining <= 0 {
		return 0
	}
	return math.Min(round4(lineQty*ratio), remaining)
}
