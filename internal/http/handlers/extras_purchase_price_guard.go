package handlers

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	entunit "github.com/bengobox/inventory-service/internal/ent/unit"
	"github.com/bengobox/inventory-service/internal/modules/stock"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
	"github.com/bengobox/inventory-service/internal/modules/units"
)

// Purchase price guard (2026-12-01). urban-loft lost tens of millions to purchase lines entered in
// the wrong unit (100 kg of cumin for 100 g, a pack price typed as a per-gram price). Every
// purchase line is checked against the item's current cost per stock unit:
//   - refused: quantity <= 0, a negative price, an order unit that cannot be turned into the stock
//     unit when either is a measure (kg vs pcs), or a price per stock unit at least block_factor
//     away from the current cost (a unit error, not a price move);
//   - confirm: at least warn_factor away, or a unit price that equals quantity x current cost (a
//     line total typed as the unit price). The caller resends with confirm_price_deviation and a
//     reason, which is kept on the order's notes.
// Factors come from tenantconfig.PriceGuardFor (tenant settings, platform env, defaults 3 and 20).

// priceGuardLine is one purchase line to check, in the unit it was ordered in.
type priceGuardLine struct {
	ItemID   uuid.UUID
	Quantity float64
	UnitCost float64
	UnitID   *uuid.UUID
}

// priceGuardIssue describes one line that needs attention.
type priceGuardIssue struct {
	Line             int     `json:"line"`
	ItemID           string  `json:"item_id"`
	SKU              string  `json:"sku"`
	Name             string  `json:"name"`
	Reason           string  `json:"reason"`
	Message          string  `json:"message"`
	CurrentCost      float64 `json:"current_cost_per_stock_unit,omitempty"`
	EnteredCost      float64 `json:"entered_cost_per_stock_unit,omitempty"`
	StockUnit        string  `json:"stock_unit,omitempty"`
	OrderUnit        string  `json:"order_unit,omitempty"`
	StockUnitsPerOne float64 `json:"stock_units_per_order_unit,omitempty"`
}

type priceGuardResult struct {
	Refused []priceGuardIssue
	Warn    []priceGuardIssue
}

// checkPurchasePrices runs the guard over the lines with two batched lookups (items, units).
func (h *InventoryExtrasHandler) checkPurchasePrices(ctx context.Context, tenantID uuid.UUID, lines []priceGuardLine) (priceGuardResult, error) {
	var res priceGuardResult
	guard := tenantconfig.PriceGuardFor(tenantconfig.Get(ctx, h.orm, tenantID))

	itemIDs := make([]uuid.UUID, 0, len(lines))
	unitIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		itemIDs = append(itemIDs, l.ItemID)
		if l.UnitID != nil {
			unitIDs = append(unitIDs, *l.UnitID)
		}
	}
	items, err := h.orm.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.IDIn(itemIDs...)).
		WithUnits().All(ctx)
	if err != nil {
		return res, err
	}
	itemByID := make(map[uuid.UUID]*ent.Item, len(items))
	for _, it := range items {
		itemByID[it.ID] = it
	}
	unitAbbr := map[uuid.UUID]string{}
	if len(unitIDs) > 0 {
		us, uerr := h.orm.Unit.Query().Where(entunit.IDIn(unitIDs...)).All(ctx)
		if uerr != nil {
			return res, uerr
		}
		for _, u := range us {
			unitAbbr[u.ID] = u.Abbreviation
		}
	}

	for i, l := range lines {
		issue := priceGuardIssue{Line: i + 1, ItemID: l.ItemID.String()}
		itm := itemByID[l.ItemID]
		if itm != nil {
			issue.SKU, issue.Name = itm.Sku, itm.Name
		}
		if l.Quantity <= 0 || math.IsNaN(l.Quantity) || math.IsInf(l.Quantity, 0) {
			issue.Reason, issue.Message = "INVALID_QUANTITY", "Quantity must be more than zero."
			res.Refused = append(res.Refused, issue)
			continue
		}
		if l.UnitCost < 0 || math.IsNaN(l.UnitCost) || math.IsInf(l.UnitCost, 0) {
			issue.Reason, issue.Message = "INVALID_PRICE", "Unit price cannot be negative."
			res.Refused = append(res.Refused, issue)
			continue
		}
		if itm == nil {
			issue.Reason, issue.Message = "UNKNOWN_ITEM", "This item does not exist for this business."
			res.Refused = append(res.Refused, issue)
			continue
		}
		stockUnit := ""
		if itm.Edges.Units != nil {
			stockUnit = itm.Edges.Units.Abbreviation
		}
		issue.StockUnit = stockUnit

		// Stock units per one order unit (1 kg = 1000 g; 1 crate = 24 btl via the item's bridge).
		perOne := 1.0
		if l.UnitID != nil {
			abbr, known := unitAbbr[*l.UnitID]
			if !known {
				issue.Reason, issue.Message = "UNKNOWN_UNIT", "The order unit does not exist. Pick a unit from the list."
				res.Refused = append(res.Refused, issue)
				continue
			}
			issue.OrderUnit = abbr
			if itm.UnitID == nil || *itm.UnitID != *l.UnitID {
				if conv, ok := stock.ConvertToStockUnit(itm, 1, abbr); ok && conv > 0 {
					perOne = conv
				} else if units.IsMeasure(abbr) || units.IsMeasure(stockUnit) {
					issue.Reason = "UNIT_NOT_CONVERTIBLE"
					issue.Message = fmt.Sprintf("%s is stocked in %s and cannot be ordered in %s. Order in %s, or set how many %s one %s holds on the item.",
						itm.Name, stockUnit, abbr, stockUnit, stockUnit, abbr)
					res.Refused = append(res.Refused, issue)
					continue
				}
			}
		}
		issue.StockUnitsPerOne = perOne

		current := stock.ItemCostPerStockUnit(itm)
		if current <= 0 || l.UnitCost == 0 {
			continue // nothing to compare against (first purchase) or free goods
		}
		entered := l.UnitCost / perOne
		issue.CurrentCost, issue.EnteredCost = roundDecimal(current), roundDecimal(entered)
		ratio := entered / current
		if ratio < 1 {
			ratio = 1 / ratio
		}
		unitLabel := stockUnit
		if unitLabel == "" {
			unitLabel = "unit"
		}
		switch {
		case ratio >= guard.Block:
			issue.Reason = "PRICE_OUT_OF_RANGE"
			issue.Message = fmt.Sprintf("%s: %.2f per %s is %.0fx the current cost of %.2f per %s. Check the unit and the price.",
				itm.Name, entered, unitLabel, ratio, current, unitLabel)
			res.Refused = append(res.Refused, issue)
		case ratio >= guard.Warn:
			issue.Reason = "PRICE_DEVIATION"
			issue.Message = fmt.Sprintf("%s: %.2f per %s is %.1fx the current cost of %.2f per %s.",
				itm.Name, entered, unitLabel, ratio, current, unitLabel)
			res.Warn = append(res.Warn, issue)
		case l.Quantity > 1 && math.Abs(entered/(l.Quantity*current)-1) < 0.15:
			issue.Reason = "PRICE_LOOKS_LIKE_TOTAL"
			issue.Message = fmt.Sprintf("%s: the unit price looks like the line total (%.2f for %g). Enter the price of one %s.",
				itm.Name, l.UnitCost, l.Quantity, firstNonEmpty(issue.OrderUnit, unitLabel))
			res.Warn = append(res.Warn, issue)
		}
	}
	return res, nil
}

// writePriceGuard answers a request the guard stopped and reports whether it did. Refusals are
// 422; warnings without a confirmation are 409 with the lines so the UI can show them and resend
// with confirm_price_deviation=true and a reason.
func writePriceGuard(w http.ResponseWriter, res priceGuardResult, confirmed bool, reason string) bool {
	if len(res.Refused) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"code":    "PRICE_GUARD_REFUSED",
			"message": res.Refused[0].Message,
			"issues":  res.Refused,
		})
		return true
	}
	if len(res.Warn) > 0 && (!confirmed || strings.TrimSpace(reason) == "") {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":    "PRICE_GUARD_CONFIRM",
			"message": "Some prices are far from the current cost. Check them, then confirm with a reason.",
			"issues":  res.Warn,
		})
		return true
	}
	return false
}

// priceGuardNote is the line kept on the order's notes when warnings were confirmed.
func priceGuardNote(res priceGuardResult, reason string) string {
	if len(res.Warn) == 0 {
		return ""
	}
	skus := make([]string, 0, len(res.Warn))
	for _, i := range res.Warn {
		skus = append(skus, firstNonEmpty(i.SKU, i.ItemID))
	}
	return fmt.Sprintf("Price check confirmed for %s: %s", strings.Join(skus, ", "), strings.TrimSpace(reason))
}

func appendNote(notes, add string) string {
	if add == "" {
		return notes
	}
	if strings.TrimSpace(notes) == "" {
		return add
	}
	return notes + "\n" + add
}

func poLinesForGuard(in []createPOLineInput) []priceGuardLine {
	out := make([]priceGuardLine, len(in))
	for i, l := range in {
		out[i] = priceGuardLine{ItemID: l.ItemID, Quantity: l.Quantity, UnitCost: l.UnitCost, UnitID: l.UnitID}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
