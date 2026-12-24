package tenantconfig

import (
	"fmt"

	"github.com/Bengo-Hub/httpware/recap"

	"github.com/bengobox/inventory-service/internal/ent"
)

// YearRecapKey is the settings-bag key holding a tenant's customised year in review options
// (label, timezone, fiscal start, staff recaps and the rest of recap.Settings). Only the keys the
// tenant changed are stored; everything else is inherited from the platform defaults.
const YearRecapKey = "year_recap"

// YearRecapOverride returns the tenant's customised recap keys, nil when it never changed any.
func YearRecapOverride(cfg *ent.TenantInventoryConfig) map[string]any {
	if cfg == nil {
		return nil
	}
	m, _ := cfg.Settings[YearRecapKey].(map[string]any)
	return m
}

// validateYearRecap refuses a year_recap block that is not an object or that the shared recap
// settings cannot read (an unknown timezone, a bad MM-DD day).
func validateYearRecap(s map[string]any) error {
	raw, present := s[YearRecapKey]
	if !present || raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be an object", YearRecapKey)
	}
	if _, err := recap.Defaults().ApplyMap(m); err != nil {
		return fmt.Errorf("%s: %w", YearRecapKey, err)
	}
	return nil
}
