package interchangeable

import (
	"context"
	"fmt"
	"sort"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/ent/item"
)

// Relation says how an alternative relates to the item asked about.
const (
	RelationGroup       = "group"       // same substitute group, both ways
	RelationAlternative = "alternative" // one-way alternative listed on the item
)

// maxGroupMembers bounds the group query; a substitute group is a handful of items.
const maxGroupMembers = 50

// Alternative is one item that can be sold in place of another, with its stock.
type Alternative struct {
	ItemID    uuid.UUID `json:"item_id"`
	SKU       string    `json:"sku"`
	Name      string    `json:"name"`
	Relation  string    `json:"relation"`
	OnHand    float64   `json:"on_hand"`
	Available float64   `json:"available"`
}

// Alternatives lists the active items that can replace itemID: its group's other members and its
// one-way alternatives, with stock summed over warehouses (only those in warehouseIDs when given,
// the outlet's warehouses). Items in stock come first.
func Alternatives(ctx context.Context, client *ent.Client, tenantID, itemID uuid.UUID, warehouseIDs map[uuid.UUID]struct{}) (Link, []Alternative, error) {
	itm, err := client.Item.Query().Where(item.TenantID(tenantID), item.ID(itemID)).Only(ctx)
	if err != nil {
		return Link{}, nil, err
	}
	link := Read(itm.Metadata)
	relation := map[uuid.UUID]string{}
	if link.Group != "" {
		members, err := client.Item.Query().
			Where(item.TenantID(tenantID), item.IsActive(true), item.IDNEQ(itemID), func(s *entsql.Selector) {
				s.Where(sqljson.ValueEQ(item.FieldMetadata, link.Group, sqljson.Path(MetaKey, "group")))
			}).
			Limit(maxGroupMembers).IDs(ctx)
		if err != nil {
			return link, nil, fmt.Errorf("interchangeable: group members: %w", err)
		}
		for _, id := range members {
			relation[id] = RelationGroup
		}
	}
	for _, id := range link.Alternatives {
		if _, ok := relation[id]; !ok {
			relation[id] = RelationAlternative
		}
	}
	if len(relation) == 0 {
		return link, []Alternative{}, nil
	}
	ids := make([]uuid.UUID, 0, len(relation))
	for id := range relation {
		ids = append(ids, id)
	}
	items, err := client.Item.Query().
		Where(item.TenantID(tenantID), item.IDIn(ids...), item.IsActive(true)).
		Select(item.FieldID, item.FieldSku, item.FieldName).All(ctx)
	if err != nil {
		return link, nil, fmt.Errorf("interchangeable: items: %w", err)
	}
	balances, err := client.InventoryBalance.Query().
		Where(inventorybalance.TenantID(tenantID), inventorybalance.ItemIDIn(ids...)).All(ctx)
	if err != nil {
		return link, nil, fmt.Errorf("interchangeable: balances: %w", err)
	}
	return link, assemble(items, balances, relation, warehouseIDs), nil
}

// assemble joins items to their stock and orders them: in stock first, then by name.
func assemble(items []*ent.Item, balances []*ent.InventoryBalance, relation map[uuid.UUID]string, warehouseIDs map[uuid.UUID]struct{}) []Alternative {
	type qty struct{ onHand, available float64 }
	stock := map[uuid.UUID]*qty{}
	for _, b := range balances {
		if len(warehouseIDs) > 0 {
			if _, ok := warehouseIDs[b.WarehouseID]; !ok {
				continue
			}
		}
		q := stock[b.ItemID]
		if q == nil {
			q = &qty{}
			stock[b.ItemID] = q
		}
		q.onHand += b.OnHand
		q.available += b.Available
	}
	out := make([]Alternative, 0, len(items))
	for _, it := range items {
		a := Alternative{ItemID: it.ID, SKU: it.Sku, Name: it.Name, Relation: relation[it.ID]}
		if q := stock[it.ID]; q != nil {
			a.OnHand, a.Available = q.onHand, q.available
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Available > 0) != (out[j].Available > 0) {
			return out[i].Available > 0
		}
		return out[i].Name < out[j].Name
	})
	return out
}
