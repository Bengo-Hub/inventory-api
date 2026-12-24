package breakbulk

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestParseAcceptsOnlyAnObjectWithAParentAndUnits(t *testing.T) {
	pid := uuid.New()
	l, err := Parse(map[string]any{"parent_item_id": pid.String(), "units_per_parent": float64(24)})
	require.NoError(t, err)
	require.Equal(t, pid, l.ParentItemID)
	require.Equal(t, 24.0, l.UnitsPerParent)

	l, err = Parse(map[string]any{"parent_sku": " CRATE-1 ", "units_per_parent": "12"})
	require.NoError(t, err)
	require.Equal(t, "CRATE-1", l.ParentSKU)

	bad := []any{
		[]any{map[string]any{"parent_sku": "X", "units_per_parent": 24}}, // an array poisons ent
		"CRATE-1",
		map[string]any{"units_per_parent": 24}, // no parent
		map[string]any{"parent_sku": "X", "units_per_parent": 1},                   // a pack of one opens nothing
		map[string]any{"parent_sku": "X", "units_per_parent": -3},                  //
		map[string]any{"parent_sku": "X"},                                          // no units
		map[string]any{"parent_item_id": "not-a-uuid", "units_per_parent": 6},      //
		map[string]any{"parent_item_id": uuid.Nil.String(), "units_per_parent": 6}, //
	}
	for i, raw := range bad {
		_, err := Parse(raw)
		require.Error(t, err, "case %d", i)
		var le *LinkError
		require.ErrorAs(t, err, &le, "case %d", i)
	}
}

func TestWriteStoresAnObjectAndReadsBackAfterJSON(t *testing.T) {
	pid := uuid.New()
	meta := Write(map[string]any{"color": "red"}, Link{ParentItemID: pid, ParentSKU: "CRATE", UnitsPerParent: 24})
	require.Equal(t, "red", meta["color"], "other metadata keys are kept")

	// Round trip through JSON, the way ent stores metadata.
	raw, err := json.Marshal(meta)
	require.NoError(t, err)
	var back map[string]any
	require.NoError(t, json.Unmarshal(raw, &back))
	_, isObject := back[MetaKey].(map[string]any)
	require.True(t, isObject, "break_bulk must be stored as an object")

	l, ok := Read(back)
	require.True(t, ok)
	require.Equal(t, pid, l.ParentItemID)
	require.Equal(t, "CRATE", l.ParentSKU)
	require.Equal(t, 24.0, l.UnitsPerParent)

	cleared := Write(back, Link{})
	_, present := cleared[MetaKey]
	require.False(t, present, "an empty link removes the key")
}

func TestReadIgnoresMalformedLinks(t *testing.T) {
	for _, meta := range []map[string]any{
		nil,
		{},
		{MetaKey: nil},
		{MetaKey: []any{"x"}},
		{MetaKey: map[string]any{"parent_sku": "X", "units_per_parent": 1}},
	} {
		_, ok := Read(meta)
		require.False(t, ok)
	}
}

func TestPacksToOpen(t *testing.T) {
	cases := []struct {
		name                      string
		qty, loose, units, parent float64
		want                      float64
	}{
		{"loose stock covers the sale", 5, 10, 24, 3, 0},
		{"exactly covered", 10, 10, 24, 3, 0},
		{"one pack covers the shortfall", 12, 2, 24, 3, 1},
		{"two packs for a big sale", 30, 2, 24, 3, 2},
		{"shortfall of exactly one pack", 26, 2, 24, 3, 1},
		{"capped at the packs on hand", 100, 0, 24, 2, 2},
		{"no packs on hand", 12, 2, 24, 0, 0},
		{"a part pack never opens", 12, 0, 24, 0.5, 0},
		{"negative loose stock counts as none", 3, -4, 6, 5, 1},
		{"negative packs count as none", 3, 0, 6, -2, 0},
		{"nothing sold", 0, 0, 24, 5, 0},
	}
	for _, c := range cases {
		require.Equal(t, c.want, PacksToOpen(c.qty, c.loose, c.units, c.parent), c.name)
	}
}

func TestAvailableWithPacks(t *testing.T) {
	require.Equal(t, 12.0+3*24, AvailableWithPacks(12, 3, 24))
	require.Equal(t, 12.0+2*24, AvailableWithPacks(12, 2.6, 24), "only sealed packs count")
	require.Equal(t, -2.0, AvailableWithPacks(-2, -1, 24), "an oversold loose balance stays honest")
}

func TestSwitchDefaultsOnAndRecordsOnlyACustomisedChoice(t *testing.T) {
	t.Setenv(EnvDefault, "")
	require.True(t, Enabled(nil), "the link is the opt-in, so the switch defaults on")
	require.True(t, Enabled(map[string]any{SettingKey: map[string]any{"enabled": true}}))
	require.False(t, Enabled(map[string]any{SettingKey: map[string]any{"enabled": false}}))
	require.Nil(t, SettingPatch(true), "choosing the default stores nothing")
	require.Equal(t, map[string]any{"enabled": false}, SettingPatch(false))

	t.Setenv(EnvDefault, "false")
	require.False(t, Enabled(nil), "the platform can change the default")
	require.Nil(t, SettingPatch(false))

	t.Setenv(EnvDefault, "garbage")
	require.True(t, Enabled(nil), "a bad platform value keeps the default on")
}

func TestValidateSetting(t *testing.T) {
	require.NoError(t, ValidateSetting(map[string]any{}))
	require.NoError(t, ValidateSetting(map[string]any{SettingKey: nil}))
	require.NoError(t, ValidateSetting(map[string]any{SettingKey: map[string]any{"enabled": false}}))
	require.Error(t, ValidateSetting(map[string]any{SettingKey: true}))
	require.Error(t, ValidateSetting(map[string]any{SettingKey: map[string]any{"enabled": "no"}}))
}
