package stock

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/modifiergroup"
	"github.com/bengobox/inventory-service/internal/ent/modifieroption"
	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
)

// lineChoices is what the options chosen on a sale line change in the stock it takes.
type lineChoices struct {
	// extra is the stock the options take on top of the dish: an accompaniment, an extra shot, or
	// the sauce of a wet fry.
	extra []explodedIngredient
	// leaveOut holds the ingredient SKUs the customer does not want. They are dropped from the
	// dish's own recipe, so a removal can never give back more than the recipe takes.
	leaveOut map[string]bool
}

// optionUse is one chosen option that takes stock.
type optionUse struct {
	sku string
	// perUnit is how much one dish takes, in uom. Empty uom is the item's own stock unit, or
	// portions when the option points to a recipe.
	perUnit float64
	uom     string
}

// readChoices sorts the chosen options into what they take and what they leave out. Pure for tests.
//
// The option's own deduction_qty is the amount, not the quantity the caller sent: every known
// caller sends the quantity of the dish there, which would count it twice. The sent quantity is
// used only when the option is not known (older callers that send a bare SKU).
func readChoices(mods []ModifierLine, options map[uuid.UUID]*ent.ModifierOption) ([]optionUse, map[string]bool) {
	uses := make([]optionUse, 0, len(mods))
	var leaveOut map[string]bool
	for _, m := range mods {
		use := optionUse{sku: m.SKU, perUnit: m.Quantity}
		if opt := options[optionID(m)]; opt != nil {
			if use.sku == "" {
				use.sku = opt.Sku
			}
			if g := opt.Edges.Group; g != nil && modifierkinds.Of(g.Kind, g.Name) == modifierkinds.Removal {
				if use.sku != "" {
					if leaveOut == nil {
						leaveOut = map[string]bool{}
					}
					leaveOut[use.sku] = true
				}
				continue
			}
			use.perUnit, use.uom = opt.DeductionQty, opt.DeductionUnit
		}
		if use.sku == "" {
			continue // words only, such as "Dry fry" with no ingredients of its own
		}
		if use.perUnit <= 0 {
			use.perUnit = 1
		}
		uses = append(uses, use)
	}
	return uses, leaveOut
}

// optionID is the inventory option a line names, or uuid.Nil.
func optionID(m ModifierLine) uuid.UUID {
	id, err := uuid.Parse(m.InventoryModifierOptionID)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// choicesOf resolves the options chosen on a line into stock. An option that points to a recipe
// takes that recipe's ingredients, so a sauce of several ingredients needs only one option.
func (s *Service) choicesOf(ctx context.Context, tenantID, warehouseID uuid.UUID, mods []ModifierLine, lineQty float64) lineChoices {
	if len(mods) == 0 {
		return lineChoices{}
	}
	uses, leaveOut := readChoices(mods, s.loadOptions(ctx, tenantID, mods))
	out := lineChoices{leaveOut: leaveOut}
	if len(uses) == 0 {
		return out
	}

	skus := make([]string, len(uses))
	for i, u := range uses {
		skus[i] = u.sku
	}
	itemsBySKU := make(map[string]*ent.Item, len(skus))
	rows, err := s.client.Item.Query().
		Where(item.TenantID(tenantID), item.SkuIn(skus...)).
		WithUnits().
		All(ctx)
	if err != nil {
		s.log.Warn("chosen options: could not load their items", zap.Error(err))
	}
	for _, it := range rows {
		itemsBySKU[it.Sku] = it
	}

	for _, u := range uses {
		qty := u.perUnit * lineQty
		itm := itemsBySKU[u.sku]
		sku := u.sku
		if itm == nil {
			// A variant SKU takes its parent's stock.
			if sku = s.resolveStockSKU(ctx, tenantID, u.sku); sku != u.sku {
				itm, _ = s.client.Item.Query().Where(item.TenantID(tenantID), item.Sku(sku)).WithUnits().Only(ctx)
			}
		}
		if ings, isBOM := s.explodeBOM(ctx, tenantID, warehouseID, sku, qty, nil); isBOM {
			out.extra = append(out.extra, ings...)
			continue
		}
		if itm != nil && itm.Type == item.TypeRECIPE && !s.isProductionItem(ctx, itm) {
			// A menu recipe without ingredients holds no stock of its own, the same as when it is
			// sold as a dish (see RecordConsumption).
			out.extra = append(out.extra, explodedIngredient{SKU: sku, Quantity: qty, Theoretical: true})
			continue
		}
		out.extra = append(out.extra, directUse(itm, sku, qty, u.uom))
	}
	return out
}

// loadOptions reads the chosen options with their groups in one query, only this company's own.
func (s *Service) loadOptions(ctx context.Context, tenantID uuid.UUID, mods []ModifierLine) map[uuid.UUID]*ent.ModifierOption {
	ids := make([]uuid.UUID, 0, len(mods))
	for _, m := range mods {
		if id := optionID(m); id != uuid.Nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.client.ModifierOption.Query().
		Where(modifieroption.IDIn(ids...), modifieroption.HasGroupWith(modifiergroup.TenantID(tenantID))).
		WithGroup().
		All(ctx)
	if err != nil {
		s.log.Warn("chosen options: could not load them, their stock is not taken", zap.Error(err))
		return nil
	}
	byID := make(map[uuid.UUID]*ent.ModifierOption, len(rows))
	for _, o := range rows {
		byID[o.ID] = o
	}
	return byID
}

// directUse is a stock line for an item taken as it is, with the amount turned into the item's
// stock unit: 20 g of an item kept in kg takes 0.02. An amount that cannot be converted takes no
// stock and is kept on the record, the same as a recipe line.
func directUse(itm *ent.Item, sku string, qty float64, uom string) explodedIngredient {
	if uom == "" || itm == nil {
		return explodedIngredient{SKU: sku, Quantity: round4(qty)}
	}
	converted, ok := ConvertToStockUnit(itm, qty, uom)
	if !ok {
		return explodedIngredient{SKU: sku, UnitMismatch: true, RequestedQty: round4(qty), RequestedUOM: uom}
	}
	line := explodedIngredient{SKU: sku, Quantity: round4(converted)}
	if converted != qty {
		line.RequestedQty, line.RequestedUOM = round4(qty), uom
	}
	return line
}
