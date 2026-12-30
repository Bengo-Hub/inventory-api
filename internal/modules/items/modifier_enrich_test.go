package items

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
)

func TestCatalogModifierGroups_OrderKindAndPreselection(t *testing.T) {
	dish := uuid.New()
	group := func(name, kind string, maxSelections int, options ...*ent.ModifierOption) *ent.ModifierGroup {
		g := &ent.ModifierGroup{ID: uuid.New(), ItemID: dish, Name: name, Kind: kind, MaxSelections: maxSelections}
		g.Edges.Options = options
		return g
	}
	got := catalogModifierGroups([]*ent.ModifierGroup{
		group("Extras", "", 5, &ent.ModifierOption{Name: "Honey"}),
		group("Old group", "", 1),
		group("Choose your accompaniment", "", 1,
			&ent.ModifierOption{Name: "Chips", IsDefault: true},
			&ent.ModifierOption{Name: "Rice", IsDefault: true}),
		group("How do you want it", "preparation", 1, &ent.ModifierOption{Name: "Wet fry"}),
	}, modifierkinds.NewWording(modifierkinds.Defaults()))[dish]

	require.Len(t, got, 3, "a group without options is left out")
	require.Equal(t, []string{"preparation", "accompaniment", "extra"}, []string{got[0].Kind, got[1].Kind, got[2].Kind})
	require.Equal(t, []string{"", "With", "Extra"}, []string{got[0].LineLabel, got[1].LineLabel, got[2].LineLabel})
	require.Equal(t, "Cooking style", got[0].KindLabel)
	require.True(t, got[1].Options[0].IsDefault)
	require.False(t, got[1].Options[1].IsDefault, "one choice allowed, so only one is preselected")
}
