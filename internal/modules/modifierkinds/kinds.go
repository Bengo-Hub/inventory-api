// Package modifierkinds says what a modifier group is for: how the dish is cooked, what is served
// with it, a plain choice such as the size, something added, or something left out. The kind gives
// a group its place in the list and the words in front of its options on tills, dockets, receipts
// and the online menu.
//
// The five kinds are fixed because stock depends on them (a removal takes ingredients out of the
// recipe). Their names and the words printed on a line are settings: a platform default that every
// company gets, and a company row only when it renames something. The ready-made groups a company
// can add to many dishes at once are kept the same way.
package modifierkinds

import (
	"sort"
	"strings"
	"unicode"
)

// The codes stored on modifier_groups.kind.
const (
	Preparation   = "preparation"
	Accompaniment = "accompaniment"
	Choice        = "choice"
	Extra         = "extra"
	Removal       = "removal"
)

// Kind is one kind of modifier group with its wording.
type Kind struct {
	Code string `json:"code"`
	// Label is the name of the kind, for example "Cooking style".
	Label string `json:"label"`
	// LinePrefix is printed in front of the chosen options on an order line, for example "With".
	// Empty prints the options alone, except for a plain choice, which prints its group name.
	LinePrefix string `json:"line_prefix"`
	// Help explains the kind to the person setting up a dish.
	Help string `json:"help,omitempty"`
}

// SetOption is one option of a ready-made group.
type SetOption struct {
	Name            string  `json:"name"`
	SKU             string  `json:"sku,omitempty"`
	PriceAdjustment float64 `json:"price_adjustment,omitempty"`
	// How much of the linked item one choice takes. Empty is one stock unit.
	DeductionQty  float64 `json:"deduction_qty,omitempty"`
	DeductionUnit string  `json:"deduction_unit,omitempty"`
	IsDefault     bool    `json:"is_default,omitempty"`
}

// Set is a ready-made group a company can add to many dishes at once.
type Set struct {
	Code          string      `json:"code"`
	Name          string      `json:"name"`
	Kind          string      `json:"kind"`
	IsRequired    bool        `json:"is_required"`
	MinSelections int         `json:"min_selections"`
	MaxSelections int         `json:"max_selections"`
	Options       []SetOption `json:"options"`
}

// Defaults returns the built-in kinds in the order they are shown and printed.
func Defaults() []Kind {
	return []Kind{
		{Code: Preparation, Label: "Cooking style", LinePrefix: "", Help: "How the kitchen makes the dish, such as grilled, dry fry or wet fry."},
		{Code: Accompaniment, Label: "Accompaniment", LinePrefix: "With", Help: "What is served with the dish, such as chips, rice or ugali."},
		{Code: Choice, Label: "Choice", LinePrefix: "", Help: "Any other choice, such as the size or the kind of milk."},
		{Code: Extra, Label: "Extra", LinePrefix: "Extra", Help: "Something added to the dish, usually for a price."},
		{Code: Removal, Label: "Leave out", LinePrefix: "No", Help: "Something the customer does not want. A linked ingredient is not taken from stock."},
	}
}

// DefaultSets returns the built-in ready-made groups.
func DefaultSets() []Set {
	return []Set{
		{
			Code: "cooking_style", Name: "Cooking style", Kind: Preparation,
			IsRequired: true, MinSelections: 1, MaxSelections: 1,
			Options: []SetOption{{Name: "Grilled"}, {Name: "Dry fry"}, {Name: "Wet fry"}},
		},
		{
			Code: "steak_doneness", Name: "How well done", Kind: Preparation,
			IsRequired: true, MinSelections: 1, MaxSelections: 1,
			Options: []SetOption{{Name: "Rare"}, {Name: "Medium"}, {Name: "Well done"}},
		},
		{
			Code: "leave_out", Name: "Leave out", Kind: Removal,
			IsRequired: false, MinSelections: 0, MaxSelections: 5,
			Options: []SetOption{{Name: "Onions"}, {Name: "Tomatoes"}, {Name: "Chilli"}, {Name: "Garlic"}, {Name: "Salt"}},
		},
	}
}

// Valid reports whether code is one of the kinds.
func Valid(code string) bool { return Position(code) < len(Defaults()) }

// Position is where a kind stands in the list: the cooking style first, then accompaniments, other
// choices, extras and what is left out. An unknown code goes last.
func Position(code string) int {
	kinds := Defaults()
	for i, k := range kinds {
		if k.Code == code {
			return i
		}
	}
	return len(kinds)
}

// Of returns the kind of a group: the stored one, or the one its name points to when none was
// chosen, so groups made before kinds existed need no work.
func Of(stored, groupName string) string {
	if Valid(stored) {
		return stored
	}
	return fromName(groupName)
}

// fromName reads the kind out of a group name. A name that says nothing is a plain choice.
func fromName(name string) string {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) == 0 {
		return Choice
	}
	has := func(stems ...string) bool {
		for _, w := range words {
			for _, s := range stems {
				if w == s || (strings.HasSuffix(s, "*") && strings.HasPrefix(w, strings.TrimSuffix(s, "*"))) {
					return true
				}
			}
		}
		return false
	}
	switch {
	case words[0] == "no", has("without", "remov*", "exclud*", "hold", "leave", "minus"):
		return Removal
	case has("extra", "extras", "topping*", "addon", "addons", "add", "additional"):
		return Extra
	case has("accompan*", "side", "sides", "served", "serve", "starch"):
		return Accompaniment
	case has("cook*", "prepar*", "doneness", "style", "fry", "fried", "grill*", "done"):
		return Preparation
	}
	return Choice
}

// Wording is the resolved wording of the kinds for one company.
type Wording map[string]Kind

// NewWording indexes a list of kinds by code.
func NewWording(kinds []Kind) Wording {
	w := make(Wording, len(kinds))
	for _, k := range kinds {
		w[k.Code] = k
	}
	return w
}

// Describe returns the kind of a group, its name, and the words printed in front of the chosen
// options on an order line. A plain choice without its own words prints the group name, so
// "Oat" reads "Milk: Oat".
func (w Wording) Describe(stored, groupName string) (kind, label, lineLabel string) {
	kind = Of(stored, groupName)
	k := w[kind]
	lineLabel = k.LinePrefix
	if kind == Choice && lineLabel == "" {
		lineLabel = groupName
	}
	return kind, k.Label, lineLabel
}

// Less orders two groups by kind, then by their own order, then by name.
func Less(kindA string, orderA int, nameA, kindB string, orderB int, nameB string) bool {
	if pa, pb := Position(kindA), Position(kindB); pa != pb {
		return pa < pb
	}
	if orderA != orderB {
		return orderA < orderB
	}
	return nameA < nameB
}

// merge lays renamed kinds over a base list. The base decides which kinds exist and their order.
// An empty label keeps the base label. LinePrefix is taken as sent, because printing no word in
// front of the options is a valid wish.
func merge(base []Kind, renamed []KindOverride) []Kind {
	out := make([]Kind, len(base))
	copy(out, base)
	for i := range out {
		for _, r := range renamed {
			if r.Code != out[i].Code {
				continue
			}
			if label := strings.TrimSpace(r.Label); label != "" {
				out[i].Label = label
			}
			if r.LinePrefix != nil {
				out[i].LinePrefix = strings.TrimSpace(*r.LinePrefix)
			}
		}
	}
	return out
}

// KindOverride is a renamed kind as stored in the settings.
type KindOverride struct {
	Code       string  `json:"code"`
	Label      string  `json:"label,omitempty"`
	LinePrefix *string `json:"line_prefix,omitempty"`
}

// mergeSets lays a company's ready-made groups over the base list: the same code replaces, a new
// code is added at the end, and a set without options removes the base one.
func mergeSets(base, own []Set) []Set {
	byCode := make(map[string]Set, len(own))
	for _, s := range own {
		byCode[s.Code] = s
	}
	out := make([]Set, 0, len(base)+len(own))
	seen := make(map[string]bool, len(base))
	for _, s := range base {
		seen[s.Code] = true
		if o, ok := byCode[s.Code]; ok {
			s = o
		}
		if len(s.Options) > 0 {
			out = append(out, s)
		}
	}
	extra := make([]Set, 0, len(own))
	for _, s := range own {
		if !seen[s.Code] && len(s.Options) > 0 {
			extra = append(extra, s)
			seen[s.Code] = true
		}
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].Name < extra[j].Name })
	return append(out, extra...)
}
