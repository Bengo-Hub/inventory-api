// Package interchangeable links items sold in place of each other (C37). Inventory owns the link;
// POS reads it to show the alternative and its stock at the till, and the sale deducts stock from
// the item that actually left the shelf.
//
// The link lives in the item's metadata under "interchangeable", so no new columns are needed:
//
//	{"group": "cooking oil 1l", "alternatives": ["<item id>", ...]}
//
// Items sharing a group substitute for each other both ways. Alternatives are one-way: this item
// may be replaced by those, not the reverse. The feature is a tenant setting in
// TenantInventoryConfig.settings ("interchangeable_items": {"enabled": true}), off by default.
package interchangeable

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// MetaKey is the item metadata key holding the link.
const MetaKey = "interchangeable"

// SettingKey is the tenant settings key that switches the feature on.
const SettingKey = "interchangeable_items"

// Bounds that keep a link readable at the till.
const (
	MaxGroupLen     = 60
	MaxAlternatives = 20
)

// Link is one item's interchangeable link.
type Link struct {
	Group        string      `json:"group,omitempty"`
	Alternatives []uuid.UUID `json:"alternatives,omitempty"`
}

// Empty reports whether the item has no link.
func (l Link) Empty() bool { return l.Group == "" && len(l.Alternatives) == 0 }

// normGroup makes a group key comparable: trimmed, lower case, single spaces.
func normGroup(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// Normalize trims the group and drops nil and repeated alternatives.
func Normalize(l Link) Link {
	out := Link{Group: normGroup(l.Group)}
	seen := map[uuid.UUID]bool{}
	for _, id := range l.Alternatives {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		out.Alternatives = append(out.Alternatives, id)
	}
	return out
}

// Validate refuses a link the till could not use.
func Validate(l Link, self uuid.UUID) error {
	l = Normalize(l)
	if len(l.Group) > MaxGroupLen {
		return fmt.Errorf("group must be at most %d characters", MaxGroupLen)
	}
	if len(l.Alternatives) > MaxAlternatives {
		return fmt.Errorf("at most %d alternatives", MaxAlternatives)
	}
	for _, id := range l.Alternatives {
		if id == self {
			return fmt.Errorf("an item cannot be its own alternative")
		}
	}
	return nil
}

// Read returns the link stored in item metadata (empty when none).
func Read(meta map[string]any) Link {
	raw, ok := meta[MetaKey].(map[string]any)
	if !ok {
		return Link{}
	}
	var l Link
	l.Group, _ = raw["group"].(string)
	switch alts := raw["alternatives"].(type) {
	case []any:
		for _, a := range alts {
			if s, ok := a.(string); ok {
				if id, err := uuid.Parse(s); err == nil {
					l.Alternatives = append(l.Alternatives, id)
				}
			}
		}
	case []string:
		for _, s := range alts {
			if id, err := uuid.Parse(s); err == nil {
				l.Alternatives = append(l.Alternatives, id)
			}
		}
	}
	return Normalize(l)
}

// Write returns a copy of meta carrying the link; an empty link removes the key.
func Write(meta map[string]any, l Link) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	l = Normalize(l)
	if l.Empty() {
		delete(out, MetaKey)
		return out
	}
	block := map[string]any{}
	if l.Group != "" {
		block["group"] = l.Group
	}
	if len(l.Alternatives) > 0 {
		ids := make([]any, 0, len(l.Alternatives))
		for _, id := range l.Alternatives {
			ids = append(ids, id.String())
		}
		block["alternatives"] = ids
	}
	out[MetaKey] = block
	return out
}

// Enabled reports whether the tenant switched interchangeable items on (off by default).
func Enabled(settings map[string]any) bool {
	s, ok := settings[SettingKey].(map[string]any)
	if !ok {
		return false
	}
	on, _ := s["enabled"].(bool)
	return on
}

// ValidateSetting refuses a malformed interchangeable_items settings block.
func ValidateSetting(settings map[string]any) error {
	raw, present := settings[SettingKey]
	if !present || raw == nil {
		return nil
	}
	s, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be an object with enabled", SettingKey)
	}
	if v, present := s["enabled"]; present {
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s.enabled must be true or false", SettingKey)
		}
	}
	return nil
}
