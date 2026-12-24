package items

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	"github.com/bengobox/inventory-service/internal/modules/breakbulk"
)

// storedMetadataKeys are item metadata keys other screens and flows own (the variant link and
// the break-bulk link). An update that does not mention one keeps the stored value; sending the
// key as null removes it.
var storedMetadataKeys = []string{MetaVariantOf, MetaVariantAttributes, breakbulk.MetaKey}

// keepStoredMetadata merges what an update sends with the item's stored metadata. Metadata is
// written whole, so without this an update that carries no metadata (bulk import, a recipe line
// refreshing an ingredient's cost) wiped every key, links included, and one that carries the
// form's own keys dropped the rest. No metadata at all keeps the stored map unchanged; otherwise
// the sent map wins and only the stored keys above it leaves out are carried over.
func keepStoredMetadata(stored, sent map[string]any) map[string]any {
	if sent == nil {
		if stored == nil {
			return nil
		}
		out := make(map[string]any, len(stored))
		for k, v := range stored {
			out[k] = v
		}
		return out
	}
	out := make(map[string]any, len(sent)+len(storedMetadataKeys))
	for k, v := range sent {
		out[k] = v
	}
	for _, k := range storedMetadataKeys {
		v, mentioned := sent[k]
		switch {
		case mentioned && v == nil && k != breakbulk.MetaKey:
			delete(out, k) // null removes; break_bulk null is removed by breakbulk.Normalize
		case !mentioned:
			if sv, ok := stored[k]; ok {
				out[k] = sv
			}
		}
	}
	return out
}

// enrichAvailableWithPacks sets AvailableWithPacks on every loose item of the page that opens
// from a sealed pack (metadata.break_bulk): its own available stock plus the whole packs
// available times the units in one pack, over the same warehouse scope as Available. One query
// loads the balances of every pack on the page. A failed lookup leaves the field unset, which
// clients read as "no packs to count", never as zero stock.
func (s *Service) enrichAvailableWithPacks(ctx context.Context, tenantID uuid.UUID, dtos []ItemDTO, scope map[uuid.UUID]struct{}) {
	parentIDs := make([]uuid.UUID, 0)
	seen := make(map[uuid.UUID]struct{})
	for i := range dtos {
		l := dtos[i].BreakBulk
		if l == nil || l.ParentItemID == uuid.Nil {
			continue
		}
		if _, ok := seen[l.ParentItemID]; !ok {
			seen[l.ParentItemID] = struct{}{}
			parentIDs = append(parentIDs, l.ParentItemID)
		}
	}
	if len(parentIDs) == 0 {
		return
	}
	bals, err := s.client.InventoryBalance.Query().
		Where(inventorybalance.TenantIDEQ(tenantID), inventorybalance.ItemIDIn(parentIDs...)).
		All(ctx)
	if err != nil {
		s.log.Warn("items: pack balances for available_with_packs", zap.Error(err))
		return
	}
	packs := make(map[uuid.UUID]float64, len(parentIDs))
	for _, b := range bals {
		if scope != nil {
			if _, ok := scope[b.WarehouseID]; !ok {
				continue
			}
		}
		packs[b.ItemID] += b.Available
	}
	for i := range dtos {
		l := dtos[i].BreakBulk
		if l == nil || l.ParentItemID == uuid.Nil {
			continue
		}
		var loose float64
		if dtos[i].Available != nil {
			loose = *dtos[i].Available
		}
		v := breakbulk.AvailableWithPacks(loose, packs[l.ParentItemID], l.UnitsPerParent)
		dtos[i].AvailableWithPacks = &v
	}
}
