package stock

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/recipe"
	"github.com/bengobox/inventory-service/internal/modules/items"
	"github.com/bengobox/inventory-service/internal/modules/modifiers"
	"github.com/bengobox/inventory-service/internal/testutil"
)

// A dish sold with a cooking style, an accompaniment, an extra and something left out takes
// exactly that from stock, and returning it gives exactly that back.
func TestChoices_MoveTheRightStockAndComeBack(t *testing.T) {
	client := testutil.SchemaClient(t, "inv_choices_")
	ctx := context.Background()
	svc := NewService(client, zap.NewNop())
	mods := modifiers.NewService(client, zap.NewNop())

	tenantID := uuid.New()
	require.NoError(t, client.Tenant.Create().SetID(tenantID).SetName("Grill").SetSlug("grill-"+tenantID.String()[:8]).Exec(ctx))
	wh := client.Warehouse.Create().SetTenantID(tenantID).SetName("Main").SetCode("MAIN").SetIsDefault(true).SaveX(ctx)
	kg := client.Unit.Create().SetName("Kilogram").SetAbbreviation("kg").SaveX(ctx)

	newItem := func(sku string, typ item.Type, qty float64) *ent.Item {
		itm := client.Item.Create().SetTenantID(tenantID).SetSku(sku).SetName(sku).SetType(typ).SetUnitID(kg.ID).SetCostPrice(10).SaveX(ctx)
		client.InventoryBalance.Create().SetTenantID(tenantID).SetItemID(itm.ID).SetWarehouseID(wh.ID).
			SetOnHand(qty).SetAvailable(qty).ExecX(ctx)
		return itm
	}
	newRecipe := func(sku string, lines map[*ent.Item]float64) *ent.Item {
		itm := newItem(sku, item.TypeRECIPE, 0)
		r := client.Recipe.Create().SetTenantID(tenantID).SetSku(sku).SetName(sku).SetItemID(itm.ID).SetKind(recipe.KindMenu).SaveX(ctx)
		for ing, qty := range lines {
			client.RecipeIngredient.Create().SetRecipeID(r.ID).SetItemID(ing.ID).SetItemSku(ing.Sku).
				SetQuantity(qty).SetUnitOfMeasure("kg").ExecX(ctx)
		}
		return itm
	}
	onHand := func(itm *ent.Item) float64 {
		return round4(client.InventoryBalance.Query().
			Where(inventorybalance.ItemID(itm.ID), inventorybalance.WarehouseID(wh.ID)).OnlyX(ctx).OnHand)
	}

	meat, onion := newItem("MEAT", item.TypeINGREDIENT, 100), newItem("ONION", item.TypeINGREDIENT, 100)
	potato, tomato := newItem("POTATO", item.TypeINGREDIENT, 100), newItem("TOMATO", item.TypeINGREDIENT, 100)
	honey := newItem("HONEY", item.TypeINGREDIENT, 100)
	dish := newRecipe("CHICKEN", map[*ent.Item]float64{meat: 1, onion: 2})
	other := newRecipe("GOAT", map[*ent.Item]float64{meat: 1})
	newRecipe("CHIPS", map[*ent.Item]float64{potato: 3})
	newRecipe("SAUCE", map[*ent.Item]float64{tomato: 1})

	group := func(name, kind string, options ...modifiers.CreateModifierOptionRequest) map[string]string {
		g, err := mods.CreateModifierGroup(ctx, tenantID, modifiers.CreateModifierGroupRequest{
			ItemID: dish.ID, Name: name, Kind: kind, MaxSelections: 1, Options: options,
		})
		require.NoError(t, err)
		ids := map[string]string{}
		for _, o := range g.Options {
			ids[o.Name] = o.ID.String()
		}
		return ids
	}
	extras := group("Extras", "", modifiers.CreateModifierOptionRequest{Name: "Honey", SKU: "HONEY", DeductionQty: 20, DeductionUnit: "g", IsActive: true})
	sides := group("Choose your accompaniment", "",
		modifiers.CreateModifierOptionRequest{Name: "Chips", SKU: "CHIPS", IsActive: true, IsDefault: true},
		modifiers.CreateModifierOptionRequest{Name: "Rice", IsActive: true, IsDefault: true})
	leave := group("Leave out", "removal", modifiers.CreateModifierOptionRequest{Name: "Onions", SKU: "ONION", IsActive: true})

	styles, err := mods.AttachModifierGroup(ctx, tenantID, modifiers.AttachGroupRequest{
		ItemIDs: []uuid.UUID{dish.ID, other.ID, uuid.New()},
		Group: modifiers.CreateModifierGroupRequest{
			Name: "Cooking style", Kind: "preparation", IsRequired: true, MinSelections: 1, MaxSelections: 1,
			Options: []modifiers.CreateModifierOptionRequest{{Name: "Dry fry", IsActive: true}, {Name: "Wet fry", SKU: "SAUCE", IsActive: true}},
		},
	})
	require.NoError(t, err)
	require.Len(t, styles.Added, 2)
	require.Len(t, styles.Skipped, 1, "an item of nobody is skipped")
	again, err := mods.AttachModifierGroup(ctx, tenantID, modifiers.AttachGroupRequest{
		ItemIDs: []uuid.UUID{dish.ID},
		Group:   modifiers.CreateModifierGroupRequest{Name: "cooking style", Options: []modifiers.CreateModifierOptionRequest{{Name: "X", IsActive: true}}},
	})
	require.NoError(t, err)
	require.Empty(t, again.Added, "a dish that has the group keeps its own")

	// The catalog lists the groups by kind, with one side preselected at most.
	list, _, err := items.NewService(client, zap.NewNop(), nil).
		ListItems(items.WithSKUFilter(ctx, []string{"CHICKEN"}), tenantID, "", "", 10, 0, nil, nil, "", nil, nil, "")
	require.NoError(t, err)
	require.Len(t, list, 1)
	kinds := make([]string, 0)
	for _, g := range list[0].ModifierGroups {
		kinds = append(kinds, g.Kind)
	}
	require.Equal(t, []string{"preparation", "accompaniment", "extra", "removal"}, kinds)
	require.True(t, list[0].ModifierGroups[1].Options[0].IsDefault)
	require.False(t, list[0].ModifierGroups[1].Options[1].IsDefault)

	// Saving the whole group again keeps the ids and the amount taken from stock.
	groupID := list[0].ModifierGroups[2].ID
	saved, err := mods.UpdateModifierGroup(ctx, tenantID, groupID, modifiers.UpdateModifierGroupRequest{
		Options: &[]modifiers.CreateModifierOptionRequest{{Name: "Honey", SKU: "HONEY", PriceAdjustment: 50, IsActive: true}, {Name: "Lemon", IsActive: true}},
	})
	require.NoError(t, err)
	require.Len(t, saved.Options, 2)
	require.Equal(t, extras["Honey"], saved.Options[0].ID.String())
	require.Equal(t, 20.0, saved.Options[0].DeductionQty)
	require.Equal(t, "g", saved.Options[0].DeductionUnit)

	style, err := mods.GetModifierGroup(ctx, tenantID, *styles.Added[0].GroupID)
	require.NoError(t, err)
	line := func(id string) ModifierLine { return ModifierLine{InventoryModifierOptionID: id, Quantity: 2} }
	orderID := uuid.New()
	_, err = svc.RecordConsumption(ctx, tenantID, ConsumptionRequest{
		OrderID: orderID, WarehouseID: wh.ID, IdempotencyKey: "sale-" + orderID.String(),
		Items: []ConsumptionItem{
			{SKU: "CHICKEN", Quantity: 2, Modifiers: []ModifierLine{line(style.Options[1].ID.String()), line(sides["Chips"]), line(extras["Honey"]), line(leave["Onions"])}},
			{SKU: "CHIPS", Quantity: 1},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 98.0, onHand(meat))
	require.Equal(t, 100.0, onHand(onion), "left out")
	require.Equal(t, 98.0, onHand(tomato), "the sauce of the wet fry")
	require.Equal(t, 91.0, onHand(potato), "two sides and one plate")
	require.Equal(t, 99.96, onHand(honey), "20 g twice, from a stock kept in kg")

	// Taking back the plate of chips leaves the chicken's chips alone.
	_, err = svc.ReverseConsumption(ctx, tenantID, ReverseConsumptionRequest{
		OrderID: orderID, Items: []ReverseConsumptionItem{{SKU: "CHIPS", Quantity: 1, OfQuantity: 1}}, IdempotencyKey: "void-chips-" + orderID.String(),
	})
	require.NoError(t, err)
	require.Equal(t, 94.0, onHand(potato))

	_, err = svc.ReverseConsumption(ctx, tenantID, ReverseConsumptionRequest{
		OrderID: orderID, Items: []ReverseConsumptionItem{{SKU: "CHICKEN", Quantity: 2, OfQuantity: 2}}, IdempotencyKey: "void-chicken-" + orderID.String(),
	})
	require.NoError(t, err)
	for _, itm := range []*ent.Item{meat, onion, tomato, potato, honey} {
		require.Equal(t, 100.0, onHand(itm), itm.Sku)
	}

	// Another company's option takes nothing here.
	require.Empty(t, svc.loadOptions(ctx, uuid.New(), []ModifierLine{line(sides["Chips"])}))
}
