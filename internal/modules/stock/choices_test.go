package stock

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bengobox/inventory-service/internal/ent"
)

func option(kind, group, sku string, qty float64, uom string) (*ent.ModifierOption, ModifierLine) {
	o := &ent.ModifierOption{ID: uuid.New(), Sku: sku, DeductionQty: qty, DeductionUnit: uom}
	o.Edges.Group = &ent.ModifierGroup{Name: group, Kind: kind}
	return o, ModifierLine{InventoryModifierOptionID: o.ID.String(), Quantity: 7}
}

func TestReadChoices(t *testing.T) {
	style, styleLine := option("", "Cooking style", "", 1, "")
	sauce, sauceLine := option("preparation", "Cooking style", "WET-FRY-SAUCE", 1, "")
	side, sideLine := option("", "Choose your accompaniment", "CHIPS", 1, "")
	honey, honeyLine := option("", "Extras", "HONEY", 20, "g")
	noOnion, noOnionLine := option("removal", "Leave out", "ONION", 1, "")
	noSalt, noSaltLine := option("", "Leave out", "", 1, "")
	options := map[uuid.UUID]*ent.ModifierOption{}
	for _, o := range []*ent.ModifierOption{style, sauce, side, honey, noOnion, noSalt} {
		options[o.ID] = o
	}

	uses, leaveOut := readChoices([]ModifierLine{
		styleLine, sauceLine, sideLine, honeyLine, noOnionLine, noSaltLine,
		{SKU: "CHEESE-SLICE", Quantity: 2},
		{InventoryModifierOptionID: uuid.NewString(), Quantity: 1},
	}, options)

	require.Equal(t, []optionUse{
		{sku: "WET-FRY-SAUCE", perUnit: 1},
		{sku: "CHIPS", perUnit: 1},
		{sku: "HONEY", perUnit: 20, uom: "g"},
		{sku: "CHEESE-SLICE", perUnit: 2},
	}, uses, "words only and unknown options take nothing, and the option's own amount is used")
	require.Equal(t, map[string]bool{"ONION": true}, leaveOut, "a removal never takes stock")
}

func TestDirectUse_TurnsTheAmountIntoTheStockUnit(t *testing.T) {
	honey := &ent.Item{Sku: "HONEY"}
	honey.Edges.Units = &ent.Unit{Name: "Kilogram", Abbreviation: "kg"}

	require.Equal(t, explodedIngredient{SKU: "HONEY", Quantity: 0.02, RequestedQty: 20, RequestedUOM: "g"}, directUse(honey, "HONEY", 20, "g"))
	require.Equal(t, explodedIngredient{SKU: "HONEY", Quantity: 2}, directUse(honey, "HONEY", 2, ""), "no unit means the stock unit")

	mismatch := directUse(honey, "HONEY", 2, "ml")
	require.True(t, mismatch.UnitMismatch)
	require.Zero(t, mismatch.Quantity, "an amount that cannot be converted takes no stock")
}

func TestSoldSKU_AnAccompanimentBelongsToItsDish(t *testing.T) {
	require.Equal(t, "CHICKEN", soldSKU("CHICKEN", "CHIPS"))
	require.Equal(t, "CHIPS", soldSKU("CHIPS", "CHIPS"))
	require.Equal(t, "CHIPS", soldSKU("", "CHIPS"), "rows written before the finished item was stored")
}
