package stock

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/consumption"
	"github.com/bengobox/inventory-service/internal/ent/consumptionline"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/ent/inventorylot"
	"github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/outboxevent"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
	"github.com/bengobox/inventory-service/internal/ent/stockbreakdown"
	"github.com/bengobox/inventory-service/internal/ent/warehouse"
)

// A sale of loose units that the loose stock cannot cover opens just enough sealed packs, in the
// sale's own transaction: the pack's layer cost moves onto the loose item, a redelivered sale opens
// nothing more, a sale past the last pack oversells the rest as before, and a tenant that turned
// the switch off opens nothing. Requires a real local Postgres via POSTGRES_URL; skipped when unset.
func TestRecordConsumption_AutoBreakBulk(t *testing.T) {
	dsn := os.Getenv("POSTGRES_URL")
	if dsn == "" {
		t.Skip("POSTGRES_URL not set; skipping DB-backed auto break-bulk test")
	}
	sqlDB, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, sqlDB.Ping())
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	tenantID := uuid.New()
	t.Cleanup(func() {
		_, _ = client.ConsumptionLine.Delete().Where(consumptionline.TenantID(tenantID)).Exec(ctx)
		_, _ = client.Consumption.Delete().Where(consumption.TenantID(tenantID)).Exec(ctx)
		_, _ = client.StockBreakdown.Delete().Where(stockbreakdown.TenantID(tenantID)).Exec(ctx)
		_, _ = client.StockAdjustment.Delete().Where(stockadjustment.TenantID(tenantID)).Exec(ctx)
		_, _ = client.InventoryLot.Delete().Where(inventorylot.TenantID(tenantID)).Exec(ctx)
		_, _ = client.InventoryBalance.Delete().Where(inventorybalance.TenantID(tenantID)).Exec(ctx)
		_, _ = client.Item.Delete().Where(item.TenantID(tenantID)).Exec(ctx)
		_, _ = client.Warehouse.Delete().Where(warehouse.TenantID(tenantID)).Exec(ctx)
		_, _ = client.OutboxEvent.Delete().Where(outboxevent.TenantID(tenantID)).Exec(ctx)
		_ = client.Tenant.DeleteOneID(tenantID).Exec(ctx)
	})
	_, err = client.Tenant.Create().SetID(tenantID).SetName("Break Bulk Test").
		SetSlug("break-bulk-test-" + tenantID.String()).Save(ctx)
	require.NoError(t, err)
	wh, err := client.Warehouse.Create().SetTenantID(tenantID).SetName("Main Store").SetCode("MAIN").
		SetIsDefault(true).Save(ctx)
	require.NoError(t, err)

	pack, err := client.Item.Create().SetTenantID(tenantID).SetSku("BB-PACK-24").SetName("Soda crate (24)").
		SetCostPrice(300).Save(ctx)
	require.NoError(t, err)
	loose, err := client.Item.Create().SetTenantID(tenantID).SetSku("BB-LOOSE").SetName("Soda 300ml").
		SetCostPrice(14).SetMetadata(map[string]any{
		"break_bulk": map[string]any{"parent_item_id": pack.ID.String(), "parent_sku": pack.Sku, "units_per_parent": 24},
	}).Save(ctx)
	require.NoError(t, err)

	_, err = client.InventoryBalance.Create().SetTenantID(tenantID).SetItemID(pack.ID).SetWarehouseID(wh.ID).
		SetOnHand(3).SetAvailable(3).Save(ctx)
	require.NoError(t, err)
	_, err = client.InventoryBalance.Create().SetTenantID(tenantID).SetItemID(loose.ID).SetWarehouseID(wh.ID).
		SetOnHand(2).SetAvailable(2).Save(ctx)
	require.NoError(t, err)
	// The crates were bought at 240 each, below their standard cost, so the test can tell a moved
	// layer cost from the standard-cost fallback.
	layerCost := 240.0
	_, err = client.InventoryLot.Create().SetTenantID(tenantID).SetItemID(pack.ID).SetWarehouseID(wh.ID).
		SetLotNumber("OPEN-BB").SetQuantity(3).SetCostPrice(layerCost).SetIsCostLayer(true).
		SetStatus(inventorylot.StatusActive).SetReceivedAt(time.Now().Add(-time.Hour)).Save(ctx)
	require.NoError(t, err)

	svc := NewService(client, zap.NewNop())
	onHand := func(id uuid.UUID) float64 {
		b, qerr := client.InventoryBalance.Query().Where(inventorybalance.TenantID(tenantID), inventorybalance.ItemID(id),
			inventorybalance.WarehouseID(wh.ID)).Only(ctx)
		require.NoError(t, qerr)
		return b.OnHand
	}
	sale := func(key string, qty float64) {
		_, serr := svc.RecordConsumption(ctx, tenantID, ConsumptionRequest{
			OrderID: uuid.New(), OrderNumber: key, WarehouseID: wh.ID, IdempotencyKey: "bb-" + tenantID.String() + "-" + key,
			Items: []ConsumptionItem{{SKU: loose.Sku, Quantity: qty}},
		})
		require.NoError(t, serr)
	}

	// 30 loose against 2 on hand: 28 short, so 2 crates open (48 loose), 20 remain.
	sale("S1", 30)
	require.Equal(t, 1.0, onHand(pack.ID))
	require.Equal(t, 20.0, onHand(loose.ID))
	bds, err := client.StockBreakdown.Query().Where(stockbreakdown.TenantID(tenantID)).All(ctx)
	require.NoError(t, err)
	require.Len(t, bds, 1)
	require.Equal(t, 2.0, bds[0].ParentQuantity)
	require.Equal(t, 48.0, bds[0].ChildQuantity)
	require.Equal(t, "auto:sale-S1", bds[0].Reference)
	require.NotNil(t, bds[0].CostAllocated)
	require.InDelta(t, 2*layerCost, *bds[0].CostAllocated, 0.001, "the crates' layer cost moves, not their standard cost")
	// The loose units sold out of the crates are costed at 240/24 = 10 each, from the moved layer.
	lines, err := client.ConsumptionLine.Query().Where(consumptionline.TenantID(tenantID), consumptionline.LotIDNotNil()).All(ctx)
	require.NoError(t, err)
	var costedAtTen float64
	for _, l := range lines {
		if l.UnitCost == 10 {
			costedAtTen += l.Quantity
		}
	}
	require.InDelta(t, 30.0, costedAtTen, 0.001)

	// The same sale delivered again changes nothing.
	sale("S1", 30)
	require.Equal(t, 1.0, onHand(pack.ID))
	require.Equal(t, 20.0, onHand(loose.ID))
	n, err := client.StockBreakdown.Query().Where(stockbreakdown.TenantID(tenantID)).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 100 loose with one crate left: it opens, and the remaining 56 oversell as before.
	sale("S2", 100)
	require.Equal(t, 0.0, onHand(pack.ID))
	require.Equal(t, -56.0, onHand(loose.ID))

	// Switch off: nothing opens even with a crate on hand.
	_, err = client.InventoryBalance.Update().Where(inventorybalance.TenantID(tenantID), inventorybalance.ItemID(pack.ID)).
		SetOnHand(1).SetAvailable(1).Save(ctx)
	require.NoError(t, err)
	tx, err := client.Tx(ctx)
	require.NoError(t, err)
	opened, err := svc.autoOpenPacks(ctx, tx, tenantID, wh.ID, loose, -56, 5, map[string]any{"auto_break_bulk": map[string]any{"enabled": false}}, uuid.Nil, "")
	require.NoError(t, err)
	require.Nil(t, opened)
	require.NoError(t, tx.Rollback())
}
