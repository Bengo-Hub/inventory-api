// Package breakbulk links a loose (retail-unit) item to the sealed pack it is sold out of, so a
// sale of loose units opens packs automatically when the loose stock runs short (auto break-bulk).
//
// The link lives in the loose item's metadata under "break_bulk", always a JSON object (never an
// array: an array in item metadata once broke ent and gave 500s on stock levels and analytics):
//
//	{"parent_item_id": "<uuid>", "parent_sku": "<sku>", "units_per_parent": 24}
//
// The link is the opt-in. The tenant switch TenantInventoryConfig.settings.auto_break_bulk
// ({"enabled": false}) turns the sale path off for a tenant; without it the platform default
// applies (on, unless INVENTORY_AUTO_BREAK_BULK=false). The opening itself is the same
// value-conserving StockBreakdown a person makes by hand (stock.Service.Breakdown).
package breakbulk

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// MetaKey is the item metadata key holding the link.
const MetaKey = "break_bulk"

// SettingKey is the tenant settings key holding the switch.
const SettingKey = "auto_break_bulk"

// EnvDefault names the platform default of the switch.
const EnvDefault = "INVENTORY_AUTO_BREAK_BULK"

// Link says which pack a loose item opens from and how many loose units one pack holds.
type Link struct {
	ParentItemID   uuid.UUID `json:"parent_item_id"`
	ParentSKU      string    `json:"parent_sku"`
	UnitsPerParent float64   `json:"units_per_parent"`
}

// Valid reports whether the link can open packs: a parent and more than one unit per pack.
func (l Link) Valid() bool {
	return (l.ParentItemID != uuid.Nil || l.ParentSKU != "") && l.UnitsPerParent > 1
}

// LinkError is a link the item form sent that cannot be saved. Handlers answer it with 422.
type LinkError struct{ Reason string }

func (e *LinkError) Error() string { return "break_bulk: " + e.Reason }

func linkErr(format string, args ...any) error {
	return &LinkError{Reason: fmt.Sprintf(format, args...)}
}

// Parse reads a link as sent by a client or stored in metadata. It refuses anything but an
// object with a parent (id or sku) and units_per_parent above 1.
func Parse(raw any) (Link, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return Link{}, linkErr("must be an object with parent_item_id or parent_sku, and units_per_parent")
	}
	var l Link
	if v, present := m["parent_item_id"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			return Link{}, linkErr("parent_item_id must be an item id")
		}
		if s = strings.TrimSpace(s); s != "" {
			id, err := uuid.Parse(s)
			if err != nil || id == uuid.Nil {
				return Link{}, linkErr("parent_item_id must be an item id")
			}
			l.ParentItemID = id
		}
	}
	if v, present := m["parent_sku"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			return Link{}, linkErr("parent_sku must be text")
		}
		l.ParentSKU = strings.TrimSpace(s)
	}
	if l.ParentItemID == uuid.Nil && l.ParentSKU == "" {
		return Link{}, linkErr("choose the pack this item is sold out of")
	}
	n, ok := number(m["units_per_parent"])
	if !ok || n <= 1 || math.IsInf(n, 0) || math.IsNaN(n) {
		return Link{}, linkErr("units_per_parent must be a number above 1")
	}
	l.UnitsPerParent = n
	return l, nil
}

// Read returns the link stored in item metadata. A missing or malformed link reads as none, so a
// bad row never breaks a sale; the item form refuses malformed links on save.
func Read(meta map[string]any) (Link, bool) {
	raw, present := meta[MetaKey]
	if !present || raw == nil {
		return Link{}, false
	}
	l, err := Parse(raw)
	if err != nil {
		return Link{}, false
	}
	return l, true
}

// Write returns a copy of meta carrying the link as an object; a link that is not valid removes
// the key.
func Write(meta map[string]any, l Link) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	if !l.Valid() {
		delete(out, MetaKey)
		return out
	}
	block := map[string]any{
		"parent_sku":       l.ParentSKU,
		"units_per_parent": l.UnitsPerParent,
	}
	if l.ParentItemID != uuid.Nil {
		block["parent_item_id"] = l.ParentItemID.String()
	}
	out[MetaKey] = block
	return out
}

// PlatformDefault is the switch for a tenant that never changed it: on, unless the platform sets
// INVENTORY_AUTO_BREAK_BULK=false. A value that does not parse keeps it on.
func PlatformDefault() bool {
	v := strings.TrimSpace(os.Getenv(EnvDefault))
	if v == "" {
		return true
	}
	b, err := strconv.ParseBool(v)
	return err != nil || b
}

// Enabled reports whether the sale path may open packs for the tenant: the tenant's own choice
// when it made one, else the platform default.
func Enabled(settings map[string]any) bool {
	if s, ok := settings[SettingKey].(map[string]any); ok {
		if on, ok := s["enabled"].(bool); ok {
			return on
		}
	}
	return PlatformDefault()
}

// SettingPatch is the settings-bag value that records a tenant's choice: nil (remove the key, so
// the tenant inherits the platform default) when the choice equals the default, else the object.
func SettingPatch(enabled bool) any {
	if enabled == PlatformDefault() {
		return nil
	}
	return map[string]any{"enabled": enabled}
}

// ValidateSetting refuses a malformed auto_break_bulk settings block.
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

// PacksToOpen is how many whole packs a sale of qty loose units must open: enough to cover what
// the loose stock lacks (a negative loose balance counts as none), never more than the sealed
// packs on hand. Any remainder oversells as before, since stock never blocks a sale.
func PacksToOpen(qty, looseOnHand, unitsPerParent, parentOnHand float64) float64 {
	if qty <= 0 || unitsPerParent <= 1 {
		return 0
	}
	shortfall := qty - math.Max(looseOnHand, 0)
	if shortfall <= 1e-9 {
		return 0
	}
	need := math.Ceil(shortfall/unitsPerParent - 1e-9)
	sealed := math.Floor(math.Max(parentOnHand, 0) + 1e-9)
	return math.Min(need, sealed)
}

// AvailableWithPacks is the loose stock plus what the whole sealed packs would open into. A
// negative pack balance counts as no packs; a negative loose balance stays, since that debt is
// paid out of the first pack opened.
func AvailableWithPacks(loose, packs, unitsPerParent float64) float64 {
	sealed := math.Floor(math.Max(packs, 0) + 1e-9)
	return math.Round((loose+sealed*unitsPerParent)*10000) / 10000
}

func number(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}
