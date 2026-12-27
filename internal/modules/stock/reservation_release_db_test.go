package stock

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/testutil"
)

// An online order holds stock at checkout. When it is finished the till's sale takes the goods and
// the hold is released, so stock must move once, however often the release is repeated.
func TestReleaseReservation(t *testing.T) {
	client := testutil.SchemaClient(t, "inv_release_")
	ctx := context.Background()
	svc := NewService(client, zap.NewNop())

	tenantID := uuid.New()
	require.NoError(t, client.Tenant.Create().SetID(tenantID).SetName("Cafe").SetSlug("cafe-"+tenantID.String()[:8]).Exec(ctx))
	wh := client.Warehouse.Create().SetTenantID(tenantID).SetName("Main").SetCode("MAIN").SetIsDefault(true).SaveX(ctx)
	juice := client.Item.Create().SetTenantID(tenantID).SetSku("JUICE").SetName("Juice").SetCostPrice(10).SaveX(ctx)
	client.InventoryBalance.Create().SetTenantID(tenantID).SetItemID(juice.ID).SetWarehouseID(wh.ID).
		SetOnHand(10).SetAvailable(10).ExecX(ctx)

	want := func(onHand, available, reserved float64) {
		t.Helper()
		b := client.InventoryBalance.Query().Where(inventorybalance.ItemID(juice.ID)).OnlyX(ctx)
		require.Equal(t, []float64{onHand, available, reserved}, []float64{b.OnHand, b.Available, b.Reserved})
	}
	hold := func(orderID uuid.UUID, qty float64) uuid.UUID {
		t.Helper()
		res, err := svc.CreateReservation(ctx, tenantID, ReservationRequest{
			OrderID: orderID, WarehouseID: wh.ID, Items: []ReservationItem{{SKU: "JUICE", Quantity: qty}},
		})
		require.NoError(t, err)
		return res.ID
	}

	order := uuid.New()
	held := hold(order, 3)
	want(10, 7, 3)

	_, err := svc.RecordConsumption(ctx, tenantID, ConsumptionRequest{
		TenantID: tenantID, OrderID: order, WarehouseID: wh.ID, Reason: "sale", IdempotencyKey: "sale-" + order.String(),
		Items: []ConsumptionItem{{SKU: "JUICE", Quantity: 3}},
	})
	require.NoError(t, err)
	want(7, 4, 3)

	// The same release several times at once, as a caller's retry after a timeout.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = svc.ReleaseReservation(ctx, tenantID, held, "order_completed")
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	want(7, 7, 0)

	require.ErrorIs(t, svc.ReleaseReservation(ctx, tenantID, uuid.New(), "x"), ErrReservationNotFound)
	require.ErrorIs(t, svc.ReleaseReservation(ctx, uuid.New(), held, "x"), ErrReservationNotFound, "another tenant's hold")

	consumed := hold(uuid.New(), 2)
	_, err = svc.ConsumeReservation(ctx, tenantID, consumed)
	require.NoError(t, err)
	require.ErrorIs(t, svc.ReleaseReservation(ctx, tenantID, consumed, "x"), ErrReservationConsumed)
	want(5, 5, 0)
}
