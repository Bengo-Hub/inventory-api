package modifiers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bengobox/inventory-service/internal/ent"
)

// Saving a group must keep the ids of the options that stay: an open bill and a customer's cart
// point at them, and their stock is found by id.
func TestPairOptions(t *testing.T) {
	chips := &ent.ModifierOption{ID: uuid.New(), Name: "Chips"}
	rice := &ent.ModifierOption{ID: uuid.New(), Name: "Rice"}
	ugali := &ent.ModifierOption{ID: uuid.New(), Name: "Ugali"}
	stored := []*ent.ModifierOption{chips, rice, ugali}

	pairs, gone := pairOptions(stored, []CreateModifierOptionRequest{
		{Name: "Chapati"},
		{ID: &rice.ID, Name: "Brown rice"},
		{Name: " chips "},
		{Name: ""},
	})

	require.Nil(t, pairs[0], "a new option")
	require.Same(t, rice, pairs[1], "renamed, matched by id")
	require.Same(t, chips, pairs[2], "matched by name when no id is sent")
	require.Nil(t, pairs[3])
	require.Equal(t, []uuid.UUID{ugali.ID}, gone)
}

// An id wins over a name another row also has, so two rows never fight over one option.
func TestPairOptions_IDFirst(t *testing.T) {
	a := &ent.ModifierOption{ID: uuid.New(), Name: "Grilled"}
	b := &ent.ModifierOption{ID: uuid.New(), Name: "Fried"}

	pairs, gone := pairOptions([]*ent.ModifierOption{a, b}, []CreateModifierOptionRequest{
		{Name: "Fried"},
		{ID: &b.ID, Name: "Dry fry"},
	})
	require.Nil(t, pairs[0])
	require.Same(t, b, pairs[1])
	require.Equal(t, []uuid.UUID{a.ID}, gone)
}
