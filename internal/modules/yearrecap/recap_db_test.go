package yearrecap

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/inventory-service/internal/ent/goodsreceipt"
	"github.com/bengobox/inventory-service/internal/ent/schema"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
	"github.com/bengobox/inventory-service/internal/ent/stockcount"
	"github.com/bengobox/inventory-service/internal/ent/stocktransfer"
	"github.com/bengobox/inventory-service/internal/testutil"
)

type fakeSettings struct{ platform, tenant string }

func (f fakeSettings) Overrides(context.Context, uuid.UUID) (string, string, error) {
	return f.platform, f.tenant, nil
}

func cardsByKey(r *recap.Recap) map[string]recap.Card {
	out := map[string]recap.Card{}
	for _, c := range r.Cards {
		out[c.Key] = c
	}
	return out
}

func wantCards(t *testing.T, r *recap.Recap, want map[string]float64, labels map[string]string) {
	t.Helper()
	c := cardsByKey(r)
	for key, v := range want {
		if got, ok := c[key]; !ok || got.Value != v {
			t.Errorf("%s = %+v, want %v", key, got, v)
		}
	}
	for key, l := range labels {
		if got := c[key].Label; !strings.HasPrefix(got, l) {
			t.Errorf("%s label %q, want %q", key, got, l)
		}
	}
}

// A 2025 stock year seen on 1 February 2026 (final): usage consumptions only, peaks in Nairobi
// time, pack openings split auto and manual, posted receipts in the main currency, damaged and
// expired write-offs, outlets limited to the warehouses they own, each person's own counts,
// adjustments and receipts, and other tenants and years left out.
func TestYearRecap(t *testing.T) {
	client, db := testutil.SchemaDB(t, "recap_")
	ctx := context.Background()
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, nairobi) }

	tenantA, tenantB, tenantC := uuid.New(), uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{tenantA, tenantB, tenantC} {
		client.Tenant.Create().SetID(id).SetName("Shop").SetSlug(fmt.Sprintf("recap-shop-%d-%s", i, id)).ExecX(ctx)
	}
	outletOne, outletTwo := uuid.New(), uuid.New()
	warehouse := func(tenantID uuid.UUID, code string, outlet uuid.UUID) uuid.UUID {
		c := client.Warehouse.Create().SetTenantID(tenantID).SetName(code).SetCode(code)
		if outlet != uuid.Nil {
			c.SetOutletID(outlet)
		}
		return c.SaveX(ctx).ID
	}
	whOne, whTwo := warehouse(tenantA, "ONE", outletOne), warehouse(tenantA, "TWO", outletTwo)
	whCentral, whB := warehouse(tenantA, "CENTRAL", uuid.Nil), warehouse(tenantB, "B", uuid.Nil)
	item := func(tenantID uuid.UUID, sku, name string) uuid.UUID {
		return client.Item.Create().SetTenantID(tenantID).SetSku(sku).SetName(name).SaveX(ctx).ID
	}
	soda, crate := item(tenantA, "SODA", "Soda 300ml"), item(tenantA, "CRATE", "Soda crate")
	item(tenantA, "BREAD", "Bread")
	item(tenantA, "FLOUR", "Maize flour")
	item(tenantB, "SODA", "Soda 300ml")

	line := func(sku string, qty float64) schema.ConsumptionItemJSON {
		return schema.ConsumptionItemJSON{SKU: sku, Quantity: qty}
	}
	consume := func(tenantID, wh uuid.UUID, reason string, when time.Time, lines ...schema.ConsumptionItemJSON) {
		client.Consumption.Create().SetTenantID(tenantID).SetOrderID(uuid.New()).SetWarehouseID(wh).
			SetReason(reason).SetItems(lines).SetCreatedAt(when).SetProcessedAt(when).ExecX(ctx)
	}
	// Two Friday evening sales in August at outlet one (the SKU's case and spaces do not matter)
	// and a Monday morning production issue in March at outlet two.
	consume(tenantA, whOne, "pos_sale", at(2025, time.August, 1, 18, 30), line("SODA", 10), line(" bread", 2))
	consume(tenantA, whOne, "sale", at(2025, time.August, 8, 18, 10), line("SODA", 5))
	consume(tenantA, whTwo, "production", at(2025, time.March, 3, 9, 0), line("FLOUR", 4))
	// Left out: a reversal, next year's sale and another tenant's sale. Last year's sale feeds growth.
	consume(tenantA, whOne, "reversal", at(2025, time.August, 15, 18, 0), line("SODA", 3))
	consume(tenantA, whOne, "pos_sale", at(2026, time.January, 2, 10, 0), line("SODA", 100))
	consume(tenantB, whB, "pos_sale", at(2025, time.August, 1, 18, 0), line("SODA", 50))
	consume(tenantA, whOne, "pos_sale", at(2024, time.May, 2, 12, 0), line("SODA", 7))

	breakdown := func(wh uuid.UUID, packs float64, ref string, when time.Time) {
		client.StockBreakdown.Create().SetTenantID(tenantA).SetParentItemID(crate).SetParentSku("CRATE").
			SetChildItemID(soda).SetChildSku("SODA").SetWarehouseID(wh).SetParentQuantity(packs).
			SetChildQuantity(packs * 24).SetConversionFactor(24).SetReference(ref).SetCreatedAt(when).ExecX(ctx)
	}
	breakdown(whOne, 2, "auto:sale-abc:0-SODA", at(2025, time.August, 1, 18, 30))
	breakdown(whTwo, 1, "BRK-1", at(2025, time.June, 5, 10, 0))
	breakdown(whOne, 4, "BRK-OLD", at(2024, time.June, 5, 10, 0))

	staff, idle, other := uuid.New(), uuid.New(), uuid.New()
	supplier := func(name, code string) uuid.UUID {
		return client.Supplier.Create().SetTenantID(tenantA).SetName(name).SetCode(code).SaveX(ctx).ID
	}
	coastal, mills := supplier("Coastal Supplies", "CST"), supplier("Mombasa Mills", "MMS")
	n := 0
	receive := func(sup, wh uuid.UUID, currency string, status goodsreceipt.Status, when time.Time, by uuid.UUID, lines ...[2]float64) {
		n++
		po := client.PurchaseOrder.Create().SetTenantID(tenantA).SetSupplierID(sup).
			SetPoNumber(fmt.Sprintf("PO-%d", n)).SetCurrency(currency).SaveX(ctx)
		gr := client.GoodsReceipt.Create().SetTenantID(tenantA).SetGrnNumber(fmt.Sprintf("GRN-%d", n)).
			SetPurchaseOrderID(po.ID).SetSupplierID(sup).SetWarehouseID(wh).SetReceivedDate(when).
			SetStatus(status).SetReceivedBy(by).SaveX(ctx)
		for _, l := range lines {
			client.GoodsReceiptLine.Create().SetTenantID(tenantA).SetGoodsReceiptID(gr.ID).SetItemID(soda).
				SetQuantityReceived(l[0]).SetQuantityAccepted(l[0]).SetUnitCost(l[1]).ExecX(ctx)
		}
	}
	receive(coastal, whOne, "KES", goodsreceipt.StatusPosted, at(2025, time.April, 10, 11, 0), staff, [2]float64{100, 50})
	receive(mills, whTwo, "KES", goodsreceipt.StatusPosted, at(2025, time.April, 20, 11, 0), staff, [2]float64{30, 100}, [2]float64{20, 10})
	receive(mills, whCentral, "USD", goodsreceipt.StatusPosted, at(2025, time.June, 1, 11, 0), other, [2]float64{10, 2})
	receive(coastal, whOne, "KES", goodsreceipt.StatusDraft, at(2025, time.May, 1, 11, 0), staff, [2]float64{999, 50})
	receive(coastal, whOne, "KES", goodsreceipt.StatusPosted, at(2026, time.January, 5, 11, 0), staff, [2]float64{999, 50})

	adjust := func(wh uuid.UUID, reason stockadjustment.Reason, change float64, ref string, when time.Time) {
		c := client.StockAdjustment.Create().SetTenantID(tenantA).SetItemID(soda).SetWarehouseID(wh).
			SetQuantityBefore(100).SetQuantityChange(change).SetQuantityAfter(100 + change).SetReason(reason).
			SetAdjustedBy(staff).SetAdjustedAt(when)
		if ref != "" {
			c.SetReference(ref)
		}
		c.ExecX(ctx)
	}
	// One bulk write-off (two lines, one reference) and a correction with no reference.
	adjust(whOne, stockadjustment.ReasonDamaged, -3, "ADJ-1", at(2025, time.July, 1, 9, 0))
	adjust(whTwo, stockadjustment.ReasonExpired, -2, "ADJ-1", at(2025, time.July, 1, 9, 0))
	adjust(whOne, stockadjustment.ReasonCorrection, -10, "", at(2025, time.September, 3, 9, 0))
	// Not hands-on work: the sale path's pack opening and a transfer. Last year's write-off.
	adjust(whOne, stockadjustment.ReasonOther, -2, "auto:sale-abc:0-SODA", at(2025, time.August, 1, 18, 30))
	adjust(whOne, stockadjustment.ReasonTransferOut, -5, "TRF-1", at(2025, time.October, 1, 9, 0))
	adjust(whOne, stockadjustment.ReasonDamaged, -5, "ADJ-0", at(2024, time.July, 1, 9, 0))

	count := func(status stockcount.Status, approved time.Time) {
		c := client.StockCount.Create().SetTenantID(tenantA).SetWarehouseID(whOne).SetStatus(status).SetCountedBy(staff)
		if !approved.IsZero() {
			c.SetApprovedAt(approved)
		}
		c.ExecX(ctx)
	}
	count(stockcount.StatusApproved, at(2025, time.September, 1, 17, 0))
	count(stockcount.StatusCounting, time.Time{})
	count(stockcount.StatusApproved, at(2024, time.September, 1, 17, 0))

	transfer := func(number string, status stocktransfer.Status, received time.Time, from, to uuid.UUID) {
		c := client.StockTransfer.Create().SetTenantID(tenantA).SetTransferNumber(number).SetStatus(status).
			SetSourceWarehouseID(from).SetDestinationWarehouseID(to)
		if !received.IsZero() {
			c.SetReceivedAt(received)
		}
		c.ExecX(ctx)
	}
	// Central store to outlet one, received. Left out: one still on the road and last year's.
	transfer("TRF-1", stocktransfer.StatusReceived, at(2025, time.October, 2, 10, 0), whCentral, whOne)
	transfer("TRF-2", stocktransfer.StatusInTransit, time.Time{}, whOne, whTwo)
	transfer("TRF-0", stocktransfer.StatusReceived, at(2024, time.October, 2, 10, 0), whOne, whTwo)

	seenAt := func() time.Time { return at(2026, time.February, 1, 9, 0) }
	newService := func(st recap.OverrideStore, cache *sharedcache.Aside) *Service {
		svc := NewService(NewStore(db), st, cache, nil)
		svc.now = seenAt
		return svc
	}
	svc := newService(fakeSettings{}, nil)

	t.Run("business", func(t *testing.T) {
		r, err := svc.Business(ctx, tenantA, 2025)
		if err != nil || r == nil {
			t.Fatalf("business: %v %v", r, err)
		}
		if !r.Final || len(r.Missing) != 0 || r.Scope != recap.ScopeBusiness {
			t.Fatalf("final %v missing %v scope %s", r.Final, r.Missing, r.Scope)
		}
		wantCards(t, r, map[string]float64{
			"inventory_units_moved": 21, "inventory_top_movers": 15, "inventory_busiest_month": 17,
			"inventory_busiest_weekday": 17, "inventory_busiest_hour": 17, "inventory_packs_opened": 3,
			"inventory_packs_auto": 2, "inventory_receipts": 3, "inventory_received_value": 8200,
			"inventory_top_supplier": 5000, "inventory_biggest_delivery_day": 100, "inventory_write_offs": 5,
			"inventory_transfers": 1, "inventory_counts": 1, "inventory_growth": 21,
		}, map[string]string{
			"inventory_top_movers": "Soda 300ml", "inventory_busiest_month": "August", "inventory_busiest_weekday": "Friday",
			"inventory_busiest_hour": "18:00", "inventory_top_supplier": "Coastal Supplies", "inventory_biggest_delivery_day": "10 April",
		})
		c := cardsByKey(r)
		if items := c["inventory_top_movers"].Items; len(items) != 3 || items[1].Label != "Maize flour" || items[2].Label != "Bread" || items[2].Value != 2 {
			t.Errorf("top movers %+v", items)
		}
		if c["inventory_received_value"].Unit != "KES" {
			t.Errorf("received value unit %q", c["inventory_received_value"].Unit)
		}
		if g := c["inventory_growth"]; g.ChangePct == nil || *g.ChangePct != 200 {
			t.Errorf("growth %+v", g)
		}
	})

	t.Run("outlets", func(t *testing.T) {
		one, err := svc.Outlet(ctx, tenantA, outletOne, 2025)
		if err != nil || one == nil || one.SubjectID != outletOne.String() {
			t.Fatalf("outlet one: %+v %v", one, err)
		}
		wantCards(t, one, map[string]float64{
			"inventory_units_moved": 17, "inventory_packs_opened": 2, "inventory_packs_auto": 2, "inventory_receipts": 1,
			"inventory_received_value": 5000, "inventory_write_offs": 3, "inventory_transfers": 1, "inventory_counts": 1,
			"inventory_growth": 17,
		}, map[string]string{"inventory_top_supplier": "Coastal Supplies"})
		two, err := svc.Outlet(ctx, tenantA, outletTwo, 2025)
		if err != nil || two == nil {
			t.Fatalf("outlet two: %+v %v", two, err)
		}
		wantCards(t, two, map[string]float64{
			"inventory_units_moved": 4, "inventory_packs_opened": 1, "inventory_received_value": 3200, "inventory_write_offs": 2,
		}, map[string]string{"inventory_busiest_month": "March", "inventory_busiest_weekday": "Monday", "inventory_top_supplier": "Mombasa Mills"})
		for _, key := range []string{"inventory_packs_auto", "inventory_growth", "inventory_transfers", "inventory_counts"} {
			if _, ok := cardsByKey(two)[key]; ok {
				t.Errorf("outlet two should have no %s card", key)
			}
		}
		// An outlet that owns no warehouse has nothing to show; the central store is never counted at an outlet.
		none, err := svc.Outlet(ctx, tenantA, uuid.New(), 2025)
		if err != nil || none == nil || len(none.Cards) != 0 || len(none.Missing) != 1 {
			t.Fatalf("outlet without warehouses: %+v %v", none, err)
		}
	})

	t.Run("staff", func(t *testing.T) {
		me, err := svc.Staff(ctx, tenantA, staff, 2025)
		if err != nil || me == nil || me.Scope != recap.ScopeStaff {
			t.Fatalf("staff: %+v %v", me, err)
		}
		wantCards(t, me, map[string]float64{
			"inventory_staff_counts": 1, "inventory_staff_adjustments": 2, "inventory_staff_receipts": 2,
			"inventory_staff_units_received": 150,
		}, nil)
		quiet, err := svc.Staff(ctx, tenantA, idle, 2025)
		if err != nil || quiet == nil || len(quiet.Cards) != 0 || quiet.Missing[0].Reason != "no_activity" {
			t.Fatalf("idle staff: %+v %v", quiet, err)
		}
		off := newService(fakeSettings{tenant: `{"staff_recaps": false}`}, nil)
		if r, err := off.Staff(ctx, tenantA, staff, 2025); err != nil || r != nil {
			t.Fatalf("staff recaps off: %v %v", r, err)
		}
	})

	t.Run("settings layers and Swahili labels", func(t *testing.T) {
		platform := newService(fakeSettings{platform: `{"top_list_size": 2}`}, nil)
		r, err := platform.Business(ctx, tenantA, 2025)
		if err != nil || len(cardsByKey(r)["inventory_top_movers"].Items) != 2 {
			t.Fatalf("platform top list size: %+v %v", r, err)
		}
		tenant := newService(fakeSettings{platform: `{"top_list_size": 2}`, tenant: `{"top_list_size": 3, "locale": "sw"}`}, nil)
		r, err = tenant.Business(ctx, tenantA, 2025)
		if err != nil || len(cardsByKey(r)["inventory_top_movers"].Items) != 3 {
			t.Fatalf("tenant top list size: %+v %v", r, err)
		}
		wantCards(t, r, nil, map[string]string{"inventory_busiest_month": "Agosti", "inventory_busiest_weekday": "Ijumaa", "inventory_biggest_delivery_day": "10 Aprili"})
		if c := cardsByKey(r)["inventory_units_moved"]; !strings.Contains(c.Caption, "Vipande 21") {
			t.Errorf("Swahili caption %q", c.Caption)
		}
	})

	t.Run("launcher", func(t *testing.T) {
		// Mid January promotes the year just ended; from 1 February nothing until 1 December.
		january := newService(fakeSettings{}, nil)
		january.now = func() time.Time { return at(2026, time.January, 15, 9, 0) }
		r, err := january.Launcher(ctx, tenantA, recap.ScopeOutlet, outletOne)
		if err != nil || r == nil || r.Year != 2025 || r.Scope != recap.ScopeOutlet {
			t.Fatalf("launcher in January: %+v %v", r, err)
		}
		if r, err := svc.Launcher(ctx, tenantA, recap.ScopeBusiness, uuid.Nil); err != nil || r != nil {
			t.Fatalf("launcher in February: %+v %v", r, err)
		}
	})

	t.Run("closed, empty and cancelled", func(t *testing.T) {
		// 2026 does not open until 1 December 2026.
		if r, err := svc.Business(ctx, tenantA, 2026); err != nil || r != nil {
			t.Fatalf("2026 on 1 February: %v %v", r, err)
		}
		r, err := svc.Business(ctx, tenantC, 2025)
		if err != nil || r == nil || len(r.Cards) != 0 || r.Missing[0].Reason != "no_activity" {
			t.Fatalf("empty year: %+v %v", r, err)
		}
		// A request that has already given up fails at once instead of waiting on the database.
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		start := time.Now()
		if _, err := svc.Business(cancelled, tenantA, 2025); err == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("cancelled request: err %v after %s", err, time.Since(start))
		}
	})

	t.Run("refresh cooldown", func(t *testing.T) {
		cache, rdb := localRedis(t)
		cached := newService(fakeSettings{}, cache)
		if _, err := cached.Business(ctx, tenantA, 2025); err != nil {
			t.Fatal(err)
		}
		key := cacheKey(tenantA, recap.ScopeBusiness, uuid.Nil, 2025)
		t.Cleanup(func() { cache.Invalidate(context.Background(), key) })
		wait, err := cached.Refresh(ctx, tenantA, recap.ScopeBusiness, uuid.Nil, 2025)
		if err != ErrRefreshTooSoon || wait <= 0 || wait > 15*time.Minute {
			t.Fatalf("refresh inside the cooldown: %v %s", err, wait)
		}
		cached.now = func() time.Time { return seenAt().Add(16 * time.Minute) }
		if _, err := cached.Refresh(ctx, tenantA, recap.ScopeBusiness, uuid.Nil, 2025); err != nil {
			t.Fatalf("refresh after the cooldown: %v", err)
		}
		if n, _ := rdb.Exists(ctx, key).Result(); n != 0 {
			t.Fatalf("cached recap still there after refresh")
		}
	})
}

// localRedis is the local Redis (INVENTORY_TEST_REDIS_URL, else localhost:6379); the test is
// skipped when none answers.
func localRedis(t *testing.T) (*sharedcache.Aside, *redis.Client) {
	t.Helper()
	url := os.Getenv("INVENTORY_TEST_REDIS_URL")
	if url == "" {
		url = "redis://localhost:6379/0"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Skipf("bad INVENTORY_TEST_REDIS_URL: %v", err)
	}
	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Skip("local redis unavailable")
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return sharedcache.New(rdb, nil), rdb
}
