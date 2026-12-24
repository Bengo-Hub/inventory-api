package breakbulk

import (
	"context"
	"fmt"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/item"
)

// maxChildren bounds the reverse lookup; a pack opens into a handful of loose items.
const maxChildren = 50

// Normalize checks the break_bulk link in an item's metadata before the item is saved and returns
// the metadata with the link completed (both the parent id and its current SKU). selfID is the
// item being saved (uuid.Nil on create) and selfSKU its SKU. A link set to null is removed.
//
// The link is refused when the pack is not one of the tenant's items, is the item itself, holds
// no stock (a service or voucher), or already opens into this item.
func Normalize(ctx context.Context, client *ent.Client, tenantID, selfID uuid.UUID, selfSKU string, meta map[string]any) (map[string]any, error) {
	raw, present := meta[MetaKey]
	if !present {
		return meta, nil
	}
	if raw == nil {
		return Write(meta, Link{}), nil
	}
	l, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	q := client.Item.Query().Where(item.TenantID(tenantID))
	if l.ParentItemID != uuid.Nil {
		q = q.Where(item.ID(l.ParentItemID))
	} else {
		q = q.Where(item.Sku(l.ParentSKU))
	}
	parent, err := q.First(ctx)
	if ent.IsNotFound(err) {
		return nil, linkErr("the pack item was not found among your items")
	}
	if err != nil {
		return nil, fmt.Errorf("break_bulk: load pack item: %w", err)
	}
	if (selfID != uuid.Nil && parent.ID == selfID) || strings.EqualFold(parent.Sku, strings.TrimSpace(selfSKU)) {
		return nil, linkErr("an item cannot open from itself")
	}
	if parent.Type == item.TypeSERVICE || parent.Type == item.TypeVOUCHER {
		return nil, linkErr("the pack must be an item that holds stock")
	}
	if back, ok := Read(parent.Metadata); ok {
		if (selfID != uuid.Nil && back.ParentItemID == selfID) || strings.EqualFold(back.ParentSKU, strings.TrimSpace(selfSKU)) {
			return nil, linkErr("%s already opens into this item", parent.Sku)
		}
	}
	l.ParentItemID, l.ParentSKU = parent.ID, parent.Sku
	return Write(meta, l), nil
}

// Child is one loose item that opens from a pack.
type Child struct {
	ItemID         uuid.UUID `json:"item_id"`
	SKU            string    `json:"sku"`
	Name           string    `json:"name"`
	UnitsPerParent float64   `json:"units_per_parent"`
}

// hasParent matches items whose metadata.break_bulk.parent_item_id is parentID.
func hasParent(parentID uuid.UUID) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		s.Where(sqljson.ValueEQ(item.FieldMetadata, parentID.String(), sqljson.Path(MetaKey, "parent_item_id")))
	}
}

// Children lists the active loose items that open from the pack parentID (the item drawer's
// "opens into" list), by name.
func Children(ctx context.Context, client *ent.Client, tenantID, parentID uuid.UUID) ([]Child, error) {
	rows, err := client.Item.Query().
		Where(item.TenantID(tenantID), item.IsActive(true), item.IDNEQ(parentID), hasParent(parentID)).
		Order(ent.Asc(item.FieldName)).
		Limit(maxChildren).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("break_bulk: children: %w", err)
	}
	out := make([]Child, 0, len(rows))
	for _, r := range rows {
		l, ok := Read(r.Metadata)
		if !ok {
			continue
		}
		out = append(out, Child{ItemID: r.ID, SKU: r.Sku, Name: r.Name, UnitsPerParent: l.UnitsPerParent})
	}
	return out, nil
}
