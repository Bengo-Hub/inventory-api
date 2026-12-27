package reorder

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	"github.com/bengobox/inventory-service/internal/testutil"
)

// TestSuggestAgainstDatabase runs the real queries: the sales rollup grouped per item and
// warehouse, the reorder-level fallback, stock still due on a sent purchase order, a draft order
// that does not count, scoping to one warehouse, and an inactive item left out.
func TestSuggestAgainstDatabase(t *testing.T) {
	client := testutil.SchemaClient(t, "reorder")
	ctx := context.Background()
	tenant := uuid.New()
	client.Tenant.Create().SetID(tenant).SetName("Hardware").SetSlug("hw-" + tenant.String()[:8]).SaveX(ctx)
	shop := client.Warehouse.Create().SetTenantID(tenant).SetName("Naivasha").SetCode("NVS").SaveX(ctx).ID
	other := client.Warehouse.Create().SetTenantID(tenant).SetName("Nakuru").SetCode("NKR").SaveX(ctx).ID
	sup := client.Supplier.Create().SetTenantID(tenant).SetName("Cement Co").SetCode("CEM").SaveX(ctx).ID

	item := func(sku string, active bool) uuid.UUID {
		return client.Item.Create().SetTenantID(tenant).SetSku(sku).SetName(sku).SetType(entitem.TypeGOODS).
			SetIsActive(active).SaveX(ctx).ID
	}
	balance := func(itemID, wh uuid.UUID, available float64, level int) {
		client.InventoryBalance.Create().SetTenantID(tenant).SetItemID(itemID).SetWarehouseID(wh).
			SetOnHand(available).SetAvailable(available).SetReorderLevel(level).SetUnitOfMeasure("pc").SaveX(ctx)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	sold := func(itemID, wh uuid.UUID, daysAgo int, qty float64) {
		client.ItemConsumptionDaily.Create().SetTenantID(tenant).SetWarehouseID(wh).SetItemID(itemID).
			SetRecipeID(uuid.Nil).SetBucketDate(today.AddDate(0, 0, -daysAgo)).SetQuantity(qty).SaveX(ctx)
	}

	cement := item("CEMENT", true)
	balance(cement, shop, 10, 0)
	balance(cement, other, 500, 0)
	// 90 sold in the last 30 days at Naivasha: 3 a day. An old sale outside the window is ignored.
	sold(cement, shop, 1, 40)
	sold(cement, shop, 10, 50)
	sold(cement, shop, 60, 900)
	sold(cement, other, 2, 30)
	po := client.PurchaseOrder.Create().SetTenantID(tenant).SetPoNumber("PO-1").SetSupplierID(sup).
		SetWarehouseID(shop).SetTotalAmount(0).SetStatus(entpo.StatusSent).SaveX(ctx)
	client.PurchaseOrderLine.Create().SetPoID(po.ID).SetItemID(cement).SetQuantityOrdered(25).
		SetQuantityReceived(5).SetUnitPrice(1).SetTotalPrice(25).SaveX(ctx)
	draft := client.PurchaseOrder.Create().SetTenantID(tenant).SetPoNumber("PO-2").SetSupplierID(sup).
		SetWarehouseID(shop).SetTotalAmount(0).SaveX(ctx)
	client.PurchaseOrderLine.Create().SetPoID(draft.ID).SetItemID(cement).SetQuantityOrdered(1000).
		SetUnitPrice(1).SetTotalPrice(1000).SaveX(ctx)

	nails := item("NAILS", true)
	balance(nails, shop, 2, 10) // no sales, below its reorder level
	retired := item("OLD-PAINT", false)
	balance(retired, shop, 0, 5)

	svc := NewService(client)
	res, err := svc.Suggest(ctx, tenant, []uuid.UUID{shop}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Suggestions) != 2 {
		t.Fatalf("got %d suggestions, want cement and nails: %+v", len(res.Suggestions), res.Suggestions)
	}
	c := res.Suggestions[0]
	// Target 3 x 21 = 63; 10 in stock and 20 still due leave 33.
	if c.SKU != "CEMENT" || c.DailyRate != 3 || c.OnOrder != 20 || c.Suggested != 33 || c.WarehouseID != shop {
		t.Fatalf("cement = %+v", c)
	}
	if n := res.Suggestions[1]; n.SKU != "NAILS" || n.Suggested != 8 || n.DaysOfCover != nil {
		t.Fatalf("nails = %+v", n)
	}

	// Flour is stocked in grams and bought in kilograms: 2 kg on order are 2,000 g, not 2.
	unit := func(name, abbr string) uuid.UUID {
		return client.Unit.Create().SetName(name).SetAbbreviation(abbr).SaveX(ctx).ID
	}
	gram, kilo := unit("Gram", "g"), unit("Kilogram", "kg")
	flour := client.Item.Create().SetTenantID(tenant).SetSku("FLOUR").SetName("Flour").SetType(entitem.TypeINGREDIENT).
		SetUnitID(gram).SaveX(ctx).ID
	client.InventoryBalance.Create().SetTenantID(tenant).SetItemID(flour).SetWarehouseID(shop).SetOnHand(1000).SetAvailable(1000).
		SetReorderLevel(5000).SetUnitOfMeasure("g").SetPreferredSupplierID(sup).SaveX(ctx)
	client.PurchaseOrderLine.Create().SetPoID(po.ID).SetItemID(flour).SetUnitID(kilo).SetQuantityOrdered(2).
		SetUnitPrice(150).SetTotalPrice(300).SaveX(ctx)
	res, err = svc.Suggest(ctx, tenant, []uuid.UUID{shop}, policy)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range res.Suggestions {
		if s.SKU != "FLOUR" {
			continue
		}
		found = true
		if s.OnOrder != 2000 || s.Suggested != 2000 || s.Unit != "g" || s.SupplierName != "Cement Co" {
			t.Fatalf("flour = %+v", s)
		}
	}
	if !found {
		t.Fatalf("flour is missing: %+v", res.Suggestions)
	}

	// Every warehouse: Nakuru's cement sells 1 a day against 500 in stock, so it needs nothing.
	all, err := svc.Suggest(ctx, tenant, nil, policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all.Suggestions {
		if s.WarehouseID == other {
			t.Fatalf("Nakuru suggested: %+v", s)
		}
	}

	// An outlet with no warehouses of its own gets nothing.
	if none, _ := svc.Suggest(ctx, tenant, []uuid.UUID{}, policy); len(none.Suggestions) != 0 {
		t.Fatalf("empty scope returned %d suggestions", len(none.Suggestions))
	}
}
