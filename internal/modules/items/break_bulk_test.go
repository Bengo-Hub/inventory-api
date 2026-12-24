package items

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeepStoredMetadata(t *testing.T) {
	stored := map[string]any{
		"variant_of":   "11111111-1111-1111-1111-111111111111",
		"break_bulk":   map[string]any{"parent_sku": "CRATE", "units_per_parent": 24.0},
		"ticket_tiers": []any{"vip"},
	}

	// No metadata sent (bulk import, recipe cost refresh): everything stored stays.
	require.Equal(t, stored, keepStoredMetadata(stored, nil))
	require.Nil(t, keepStoredMetadata(nil, nil))

	// The form sends its own keys: they win, the links it did not mention stay, other keys it
	// owns and left out are dropped (the form sends the whole map it owns).
	got := keepStoredMetadata(stored, map[string]any{"is_recurring": true})
	require.Equal(t, true, got["is_recurring"])
	require.Equal(t, stored["variant_of"], got["variant_of"])
	require.Equal(t, stored["break_bulk"], got["break_bulk"])
	require.NotContains(t, got, "ticket_tiers")

	// Null removes a variant link; a null break_bulk is left for breakbulk.Normalize to remove.
	got = keepStoredMetadata(stored, map[string]any{"variant_of": nil, "break_bulk": nil})
	require.NotContains(t, got, "variant_of")
	require.Contains(t, got, "break_bulk")
	require.Nil(t, got["break_bulk"])

	// A new value replaces the stored one.
	link := map[string]any{"parent_sku": "TRAY", "units_per_parent": 30.0}
	got = keepStoredMetadata(stored, map[string]any{"break_bulk": link})
	require.Equal(t, link, got["break_bulk"])

	// The sent map is never modified.
	sent := map[string]any{"a": 1}
	_ = keepStoredMetadata(stored, sent)
	require.Equal(t, map[string]any{"a": 1}, sent)
}
