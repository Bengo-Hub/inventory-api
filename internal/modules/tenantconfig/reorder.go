package tenantconfig

import (
	"fmt"
	"os"
	"strconv"

	"github.com/bengobox/inventory-service/internal/ent"
)

// ReorderPolicy drives reorder suggestions: how many days of sales set the daily rate, how long
// a supplier takes to deliver, and how many days of stock an order should cover on top of that.
// A tenant sets settings.reorder {lookback_days, lead_time_days, cover_days} on its inventory
// config; the platform defaults come from INVENTORY_REORDER_LOOKBACK_DAYS, _LEAD_TIME_DAYS and
// _COVER_DAYS, then 30, 7 and 14.
type ReorderPolicy struct {
	LookbackDays int `json:"lookback_days"`
	LeadTimeDays int `json:"lead_time_days"`
	CoverDays    int `json:"cover_days"`
}

var reorderKeys = []struct {
	key, env string
	def      int
	min, max int
}{
	{"lookback_days", "INVENTORY_REORDER_LOOKBACK_DAYS", 30, 7, 365},
	{"lead_time_days", "INVENTORY_REORDER_LEAD_TIME_DAYS", 7, 0, 180},
	{"cover_days", "INVENTORY_REORDER_COVER_DAYS", 14, 1, 365},
}

// ReorderPolicyFor resolves each value from the tenant setting, then the platform env, then the
// built-in default.
func ReorderPolicyFor(cfg *ent.TenantInventoryConfig) ReorderPolicy {
	var tenant map[string]any
	if cfg != nil && cfg.Settings != nil {
		tenant, _ = cfg.Settings["reorder"].(map[string]any)
	}
	vals := make([]int, len(reorderKeys))
	for i, k := range reorderKeys {
		vals[i] = k.def
		if v, err := strconv.Atoi(os.Getenv(k.env)); err == nil && v >= k.min && v <= k.max {
			vals[i] = v
		}
		if v, ok := daysOf(tenant[k.key], k.min, k.max); ok {
			vals[i] = v
		}
	}
	return ReorderPolicy{LookbackDays: vals[0], LeadTimeDays: vals[1], CoverDays: vals[2]}
}

func validateReorder(s map[string]any) error {
	raw, present := s["reorder"]
	if !present || raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("reorder must be an object with lookback_days, lead_time_days and cover_days")
	}
	for _, k := range reorderKeys {
		if v, present := m[k.key]; present && v != nil {
			if _, ok := daysOf(v, k.min, k.max); !ok {
				return fmt.Errorf("reorder.%s must be a whole number of days between %d and %d", k.key, k.min, k.max)
			}
		}
	}
	return nil
}

func daysOf(v any, lo, hi int) (int, bool) {
	var n int
	switch t := v.(type) {
	case float64:
		if t != float64(int(t)) {
			return 0, false
		}
		n = int(t)
	case int:
		n = t
	case string:
		p, err := strconv.Atoi(t)
		if err != nil {
			return 0, false
		}
		n = p
	default:
		return 0, false
	}
	return n, n >= lo && n <= hi
}
