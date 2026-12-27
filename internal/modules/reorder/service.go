// Package reorder suggests what to order per outlet warehouse from how fast each item sells.
//
// The daily rate is the item's sales over the tenant's lookback window, read from the day-grain
// consumption rollup (one grouped query, so the cost does not grow with the number of sale
// lines). An order should cover the supplier's lead time plus the tenant's cover days; stock on
// hand and stock already on sent purchase orders count against it. Items without recent sales
// still appear when they sit at or below their reorder level.
package reorder

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entbalance "github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	entdaily "github.com/bengobox/inventory-service/internal/ent/itemconsumptiondaily"
	"github.com/bengobox/inventory-service/internal/ent/predicate"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	entpoline "github.com/bengobox/inventory-service/internal/ent/purchaseorderline"
	entsupplier "github.com/bengobox/inventory-service/internal/ent/supplier"
	entunit "github.com/bengobox/inventory-service/internal/ent/unit"
	"github.com/bengobox/inventory-service/internal/modules/stockcalc"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

// MaxSuggestions bounds one response.
const MaxSuggestions = 500

// Suggestion is one item at one warehouse that needs ordering. Every quantity is in Unit, the item's
// stock unit; suppliers are often ordered from in another one.
type Suggestion struct {
	ItemID       uuid.UUID  `json:"item_id"`
	SKU          string     `json:"sku"`
	Name         string     `json:"name"`
	Unit         string     `json:"unit,omitempty"`
	WarehouseID  uuid.UUID  `json:"warehouse_id"`
	Available    float64    `json:"available"`
	OnOrder      float64    `json:"on_order"`
	ReorderLevel int        `json:"reorder_level"`
	DailyRate    float64    `json:"daily_rate"`
	DaysOfCover  *float64   `json:"days_of_cover"`
	Target       float64    `json:"target"`
	Suggested    float64    `json:"suggested_quantity"`
	SupplierID   *uuid.UUID `json:"preferred_supplier_id,omitempty"`
	SupplierName string     `json:"preferred_supplier_name,omitempty"`
}

// Result is the list plus the policy it was computed with.
type Result struct {
	Policy      tenantconfig.ReorderPolicy `json:"policy"`
	ScopeLabel  string                     `json:"scope_label,omitempty"`
	Suggestions []Suggestion               `json:"suggestions"`
}

// Service computes suggestions.
type Service struct {
	client *ent.Client
	now    func() time.Time
}

// NewService builds the service.
func NewService(client *ent.Client) *Service {
	return &Service{client: client, now: time.Now}
}

type key struct{ item, wh uuid.UUID }

// Suggest lists items to order. warehouseIDs nil means every warehouse of the tenant; an empty,
// non-nil list (an outlet with no warehouses of its own) means none.
func (s *Service) Suggest(ctx context.Context, tenantID uuid.UUID, warehouseIDs []uuid.UUID, policy tenantconfig.ReorderPolicy) (*Result, error) {
	if warehouseIDs != nil && len(warehouseIDs) == 0 {
		return &Result{Policy: policy, Suggestions: []Suggestion{}}, nil
	}
	since := s.now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -policy.LookbackDays)

	// 1. Sales per item and warehouse over the lookback window.
	dailyWhere := []predicate.ItemConsumptionDaily{entdaily.TenantID(tenantID), entdaily.BucketDateGTE(since)}
	if warehouseIDs != nil {
		dailyWhere = append(dailyWhere, entdaily.WarehouseIDIn(warehouseIDs...))
	}
	var sold []struct {
		ItemID      uuid.UUID `json:"item_id"`
		WarehouseID uuid.UUID `json:"warehouse_id"`
		Qty         float64   `json:"qty"`
	}
	if err := s.client.ItemConsumptionDaily.Query().Where(dailyWhere...).
		GroupBy(entdaily.FieldItemID, entdaily.FieldWarehouseID).
		Aggregate(func(sel *entsql.Selector) string {
			return entsql.As(entsql.Sum(sel.C(entdaily.FieldQuantity)), "qty")
		}).
		Scan(ctx, &sold); err != nil {
		return nil, fmt.Errorf("reorder: sum sales: %w", err)
	}
	rate := make(map[key]float64, len(sold))
	soldItems := make([]uuid.UUID, 0, len(sold))
	for _, r := range sold {
		if r.Qty <= 0 {
			continue
		}
		rate[key{r.ItemID, r.WarehouseID}] = r.Qty / float64(policy.LookbackDays)
		soldItems = append(soldItems, r.ItemID)
	}

	// 2. Balances for items that sold, or that sit at or below their reorder level.
	balWhere := []predicate.InventoryBalance{
		entbalance.TenantID(tenantID),
		entbalance.Or(
			entbalance.ItemIDIn(soldItems...),
			entbalance.And(entbalance.ReorderLevelGT(0), func(sel *entsql.Selector) {
				sel.Where(entsql.ColumnsLTE(sel.C(entbalance.FieldAvailable), sel.C(entbalance.FieldReorderLevel)))
			}),
		),
	}
	if warehouseIDs != nil {
		balWhere = append(balWhere, entbalance.WarehouseIDIn(warehouseIDs...))
	}
	balances, err := s.client.InventoryBalance.Query().Where(balWhere...).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("reorder: balances: %w", err)
	}
	if len(balances) == 0 {
		return &Result{Policy: policy, Suggestions: []Suggestion{}}, nil
	}

	// 3. Quantity still to arrive on sent or part-received purchase orders.
	poWhere := []predicate.PurchaseOrder{
		entpo.TenantID(tenantID),
		entpo.StatusIn(entpo.StatusSent, entpo.StatusPartiallyReceived),
	}
	if warehouseIDs != nil {
		poWhere = append(poWhere, entpo.WarehouseIDIn(warehouseIDs...))
	}
	lines, err := s.client.PurchaseOrderLine.Query().
		Where(entpoline.HasPurchaseOrderWith(poWhere...)).
		WithPurchaseOrder(func(q *ent.PurchaseOrderQuery) { q.Select(entpo.FieldWarehouseID) }).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("reorder: open purchase orders: %w", err)
	}
	inStockUnit, err := s.stockUnitConverter(ctx, tenantID, lines)
	if err != nil {
		return nil, err
	}
	onOrder := map[key]float64{}
	for _, l := range lines {
		// A purchase order without a receiving warehouse cannot be counted against any location.
		if l.Edges.PurchaseOrder == nil || l.Edges.PurchaseOrder.WarehouseID == nil {
			continue
		}
		if open := l.QuantityOrdered - l.QuantityReceived - l.QuantityClosed; open > 0 {
			onOrder[key{l.ItemID, *l.Edges.PurchaseOrder.WarehouseID}] += inStockUnit(l, open)
		}
	}

	out := make([]Suggestion, 0, len(balances))
	itemIDs := make([]uuid.UUID, 0, len(balances))
	for _, b := range balances {
		k := key{b.ItemID, b.WarehouseID}
		sg := compute(b.Available, onOrder[k], rate[k], b.ReorderLevel, b.ReorderQuantity, policy)
		if sg.Suggested <= 0 {
			continue
		}
		sg.ItemID, sg.WarehouseID, sg.SupplierID = b.ItemID, b.WarehouseID, b.PreferredSupplierID
		out = append(out, sg)
		itemIDs = append(itemIDs, b.ItemID)
	}

	// 4. Names and stock units, skipping inactive items.
	items, err := s.client.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.IDIn(itemIDs...)).
		WithUnits().
		Select(entitem.FieldSku, entitem.FieldName, entitem.FieldIsActive, entitem.FieldUnitID).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("reorder: items: %w", err)
	}
	byID := make(map[uuid.UUID]*ent.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	kept := out[:0]
	for _, sg := range out {
		it := byID[sg.ItemID]
		if it == nil || !it.IsActive {
			continue
		}
		sg.SKU, sg.Name = it.Sku, it.Name
		if it.Edges.Units != nil {
			sg.Unit = it.Edges.Units.Abbreviation
		}
		kept = append(kept, sg)
	}
	sortByUrgency(kept)
	if len(kept) > MaxSuggestions {
		kept = kept[:MaxSuggestions]
	}
	if err := s.nameSuppliers(ctx, tenantID, kept); err != nil {
		return nil, err
	}
	return &Result{Policy: policy, Suggestions: kept}, nil
}

// stockUnitConverter returns a function that expresses a purchase order line's quantity in its
// item's stock unit, by the same rule goods receipts use: 5 kg of flour stocked in grams are 5,000,
// and a unit that cannot be converted counts as entered.
func (s *Service) stockUnitConverter(ctx context.Context, tenantID uuid.UUID, lines []*ent.PurchaseOrderLine) (func(*ent.PurchaseOrderLine, float64) float64, error) {
	var itemIDs, unitIDs []uuid.UUID
	seen := map[uuid.UUID]bool{}
	add := func(ids []uuid.UUID, id uuid.UUID) []uuid.UUID {
		if seen[id] {
			return ids
		}
		seen[id] = true
		return append(ids, id)
	}
	for _, l := range lines {
		if l.UnitID != nil {
			itemIDs, unitIDs = add(itemIDs, l.ItemID), add(unitIDs, *l.UnitID)
		}
	}
	itemByID, unitName := map[uuid.UUID]*ent.Item{}, map[uuid.UUID]string{}
	if len(unitIDs) > 0 {
		items, err := s.client.Item.Query().Where(entitem.TenantID(tenantID), entitem.IDIn(itemIDs...)).WithUnits().All(ctx)
		if err != nil {
			return nil, fmt.Errorf("reorder: items on order: %w", err)
		}
		for _, it := range items {
			itemByID[it.ID] = it
		}
		lineUnits, err := s.client.Unit.Query().Where(entunit.IDIn(unitIDs...)).All(ctx)
		if err != nil {
			return nil, fmt.Errorf("reorder: units on order: %w", err)
		}
		for _, u := range lineUnits {
			unitName[u.ID] = u.Abbreviation
		}
	}
	return func(l *ent.PurchaseOrderLine, qty float64) float64 {
		if l.UnitID == nil {
			return qty
		}
		it := itemByID[l.ItemID]
		if it == nil || (it.UnitID != nil && *it.UnitID == *l.UnitID) {
			return qty
		}
		if converted, ok := stockcalc.ConvertToStockUnit(it, qty, unitName[*l.UnitID]); ok {
			return converted
		}
		return qty
	}, nil
}

// nameSuppliers fills in the preferred suppliers' names, so a buyer can start one order for each.
func (s *Service) nameSuppliers(ctx context.Context, tenantID uuid.UUID, list []Suggestion) error {
	var ids []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, sg := range list {
		if sg.SupplierID != nil && !seen[*sg.SupplierID] {
			seen[*sg.SupplierID] = true
			ids = append(ids, *sg.SupplierID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	suppliers, err := s.client.Supplier.Query().Where(entsupplier.TenantID(tenantID), entsupplier.IDIn(ids...)).
		Select(entsupplier.FieldName).All(ctx)
	if err != nil {
		return fmt.Errorf("reorder: suppliers: %w", err)
	}
	name := make(map[uuid.UUID]string, len(suppliers))
	for _, sup := range suppliers {
		name[sup.ID] = sup.Name
	}
	for i := range list {
		if list[i].SupplierID != nil {
			list[i].SupplierName = name[*list[i].SupplierID]
		}
	}
	return nil
}

// compute works out one item's need. The order covers lead time plus cover days at the daily
// rate; with no recent sales it refills to the reorder level. A set reorder quantity is the
// smallest order.
func compute(available, onOrder, daily float64, reorderLevel, reorderQty int, p tenantconfig.ReorderPolicy) Suggestion {
	sg := Suggestion{Available: available, OnOrder: onOrder, ReorderLevel: reorderLevel, DailyRate: round2(daily)}
	target := daily * float64(p.LeadTimeDays+p.CoverDays)
	if float64(reorderLevel) > target {
		target = float64(reorderLevel)
	}
	sg.Target = round2(target)
	if daily > 0 {
		c := round2(math.Max(available, 0) / daily)
		sg.DaysOfCover = &c
		// Enough stock to last past the lead time plus cover needs nothing yet.
		if available+onOrder >= target {
			return sg
		}
	} else if available > float64(reorderLevel) || reorderLevel <= 0 {
		return sg
	}
	need := math.Ceil(target - math.Max(available, 0) - onOrder)
	if need <= 0 {
		return sg
	}
	if float64(reorderQty) > need {
		need = float64(reorderQty)
	}
	sg.Suggested = need
	return sg
}

// sortByUrgency puts the fewest days of cover first; items without a sales rate follow, lowest
// stock first.
func sortByUrgency(list []Suggestion) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i].DaysOfCover, list[j].DaysOfCover
		switch {
		case a != nil && b != nil:
			return *a < *b
		case a != nil:
			return true
		case b != nil:
			return false
		default:
			return list[i].Available < list[j].Available
		}
	})
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
