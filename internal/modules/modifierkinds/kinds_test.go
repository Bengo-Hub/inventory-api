package modifierkinds

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// Groups made before kinds existed get their kind from their name.
func TestOf_ReadsTheKindFromTheNameWhenNoneIsStored(t *testing.T) {
	cases := map[string]string{
		"Cooking style":                Preparation,
		"How would you like it cooked": Preparation,
		"Choose your accompaniment":    Accompaniment,
		"Pick a side":                  Accompaniment,
		"Extras":                       Extra,
		"Pizza Extras":                 Extra,
		"Toppings":                     Extra,
		"Add-ons":                      Extra,
		"No thanks":                    Removal,
		"Remove toppings":              Removal,
		"Leave out":                    Removal,
		"Size":                         Choice,
		"Milk":                         Choice,
		"Inside or outside":            Choice,
		"":                             Choice,
	}
	for name, want := range cases {
		require.Equal(t, want, Of("", name), name)
	}
	require.Equal(t, Preparation, Of(Preparation, "Extras"), "a stored kind wins over the name")
	require.Equal(t, Extra, Of("something else", "Extras"), "an unknown stored kind falls back to the name")
}

func TestDescribe_SaysWhatIsPrintedInFrontOfTheOptions(t *testing.T) {
	w := NewWording(Defaults())

	kind, label, line := w.Describe("", "Cooking style")
	require.Equal(t, []string{Preparation, "Cooking style", ""}, []string{kind, label, line})

	kind, label, line = w.Describe("", "Choose your accompaniment")
	require.Equal(t, []string{Accompaniment, "Accompaniment", "With"}, []string{kind, label, line})

	kind, label, line = w.Describe("", "Milk")
	require.Equal(t, []string{Choice, "Choice", "Milk"}, []string{kind, label, line}, "a plain choice prints its group name")
}

func TestLess_CookingStyleThenAccompanimentThenExtras(t *testing.T) {
	require.True(t, Less(Preparation, 9, "Style", Accompaniment, 0, "Side"))
	require.True(t, Less(Accompaniment, 9, "Side", Extra, 0, "Extras"))
	require.True(t, Less(Extra, 1, "B", Extra, 2, "A"), "same kind keeps the group's own order")
	require.True(t, Less(Extra, 1, "A", Extra, 1, "B"))
}

// The platform value applies to everybody, and a company row only changes what it names.
func TestResolve_CompanyOverPlatformOverDefault(t *testing.T) {
	platform := map[string]string{KindsConfigKey: `[{"code":"accompaniment","label":"Side dish","line_prefix":"Side"}]`}
	own := map[string]string{
		KindsConfigKey: `[{"code":"accompaniment","label":"Served with"},{"code":"extra","line_prefix":""}]`,
		SetsConfigKey:  `[{"code":"steak_doneness","name":"x","kind":"preparation","options":[]},{"code":"sauce","name":"Sauce","kind":"choice","max_selections":1,"options":[{"name":"Pepper"}]}]`,
	}

	s := resolve(platform, own)
	w := NewWording(s.Kinds)
	require.Equal(t, "Served with", w[Accompaniment].Label)
	require.Equal(t, "Side", w[Accompaniment].LinePrefix, "the company did not touch the printed word")
	require.Equal(t, "", w[Extra].LinePrefix, "an empty printed word is a valid wish")
	require.Equal(t, "Extra", w[Extra].Label)

	codes := make([]string, 0, len(s.Sets))
	for _, set := range s.Sets {
		codes = append(codes, set.Code)
	}
	require.Equal(t, []string{"cooking_style", "leave_out", "sauce"}, codes)

	require.Equal(t, resolve(nil, nil), resolve(map[string]string{KindsConfigKey: "not json"}, nil), "a bad row changes nothing")
}

func TestKindChanges_KeepsOnlyTheDifferences(t *testing.T) {
	with, side := "With", "Side"
	got, err := kindChanges(Defaults(), []KindOverride{
		{Code: Preparation, Label: "Cooking style"},
		{Code: Accompaniment, Label: " Served with ", LinePrefix: &with},
		{Code: Extra, LinePrefix: &side},
	})
	require.NoError(t, err)
	raw, _ := json.Marshal(got)
	require.JSONEq(t, `[{"code":"accompaniment","label":"Served with"},{"code":"extra","line_prefix":"Side"}]`, string(raw))

	_, err = kindChanges(Defaults(), []KindOverride{{Code: "sauce", Label: "Sauce"}})
	var invalid *ValidationError
	require.True(t, errors.As(err, &invalid))
}

func TestSetChanges_KeepsOwnGroupsAndHidesRemovedOnes(t *testing.T) {
	base := DefaultSets()
	got, err := setChanges(base, []Set{base[0], {Name: "Steak sauce", Kind: Choice, Options: []SetOption{{Name: "Pepper"}}}})
	require.NoError(t, err)

	require.Len(t, got, 3)
	require.Equal(t, "steak_sauce", got[0].Code)
	require.Equal(t, 1, got[0].MaxSelections)

	raw, _ := json.Marshal(got)
	s := resolve(nil, map[string]string{SetsConfigKey: string(raw)})
	require.Len(t, s.Sets, 2)
	require.Equal(t, "cooking_style", s.Sets[0].Code)
	require.Equal(t, "steak_sauce", s.Sets[1].Code)

	_, err = setChanges(base, []Set{{Name: "Sauce", Kind: Choice}})
	require.Error(t, err)

	reset, err := setChanges(base, nil)
	require.NoError(t, err)
	require.Empty(t, reset, "an empty list goes back to the platform groups")
}
