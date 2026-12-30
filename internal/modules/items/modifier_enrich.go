package items

import (
	"context"
	"sort"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/modifiergroup"
	"github.com/bengobox/inventory-service/internal/ent/modifieroption"
	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
)

// enrichModifierGroups attaches each item's active modifier groups + options (e.g. "Extra
// Honey" on a Dawa) to its DTO in one batched query — mirrors enrichPrices' batch-by-itemIDs
// shape. Best-effort: a query failure leaves ModifierGroups unset rather than failing the
// whole item list, since a catalog read must never break because of a modifier lookup.
func (s *Service) enrichModifierGroups(ctx context.Context, tenantID uuid.UUID, dtos []ItemDTO) {
	if len(dtos) == 0 {
		return
	}
	itemIDs := make([]uuid.UUID, len(dtos))
	for i := range dtos {
		itemIDs[i] = dtos[i].ID
	}

	groups, err := s.client.ModifierGroup.Query().
		Where(modifiergroup.TenantID(tenantID), modifiergroup.ItemIDIn(itemIDs...)).
		WithOptions(func(oq *ent.ModifierOptionQuery) {
			oq.Where(modifieroption.IsActive(true)).
				Order(ent.Asc(modifieroption.FieldDisplayOrder))
		}).
		All(ctx)
	if err != nil || len(groups) == 0 {
		return
	}

	byItem := catalogModifierGroups(groups, modifierkinds.NewWording(modifierkinds.Load(ctx, s.client, tenantID).Kinds))
	for i := range dtos {
		if gs, ok := byItem[dtos[i].ID]; ok {
			dtos[i].ModifierGroups = gs
		}
	}
}

// catalogModifierGroups turns stored groups into what tills and the online menu read, per item and
// in the order of their kinds: the cooking style first, then accompaniments, choices, extras and
// what is left out. A group with no active option is left out, since nobody could answer it. A
// group never comes with more options already chosen than it allows.
func catalogModifierGroups(groups []*ent.ModifierGroup, words modifierkinds.Wording) map[uuid.UUID][]ItemModifierGroup {
	byItem := make(map[uuid.UUID][]ItemModifierGroup)
	for _, g := range groups {
		if len(g.Edges.Options) == 0 {
			continue
		}
		preselected := 0
		opts := make([]ItemModifierOption, 0, len(g.Edges.Options))
		for _, o := range g.Edges.Options {
			isDefault := o.IsDefault && preselected < max(1, g.MaxSelections)
			if isDefault {
				preselected++
			}
			opts = append(opts, ItemModifierOption{
				ID:              o.ID,
				Name:            o.Name,
				SKU:             o.Sku,
				PriceAdjustment: o.PriceAdjustment,
				IsDefault:       isDefault,
			})
		}
		kind, label, lineLabel := words.Describe(g.Kind, g.Name)
		byItem[g.ItemID] = append(byItem[g.ItemID], ItemModifierGroup{
			ID:            g.ID,
			Name:          g.Name,
			Kind:          kind,
			KindLabel:     label,
			LineLabel:     lineLabel,
			IsRequired:    g.IsRequired,
			MinSelections: g.MinSelections,
			MaxSelections: g.MaxSelections,
			DisplayOrder:  g.DisplayOrder,
			Options:       opts,
		})
	}
	for _, gs := range byItem {
		sort.SliceStable(gs, func(i, j int) bool {
			return modifierkinds.Less(gs[i].Kind, gs[i].DisplayOrder, gs[i].Name, gs[j].Kind, gs[j].DisplayOrder, gs[j].Name)
		})
	}
	return byItem
}
