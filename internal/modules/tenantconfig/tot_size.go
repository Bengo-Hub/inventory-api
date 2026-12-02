package tenantconfig

import (
	"fmt"
	"os"
	"strconv"

	"github.com/bengobox/inventory-service/internal/ent"
)

// DefaultTotML is the platform default size of a spirits tot (one pour), in ml. Bars in Kenya pour
// 30 ml; a tenant that pours another measure sets settings.tot_ml on its inventory config, and the
// platform can change the default with INVENTORY_DEFAULT_TOT_ML.
const DefaultTotML = 30.0

// Bounds for a tot: anything outside is a typo, not a measure.
const (
	minTotML = 10.0
	maxTotML = 100.0
)

// TotMLFor resolves the tenant's tot size: its own setting, then the platform env, then 30 ml.
func TotMLFor(cfg *ent.TenantInventoryConfig) float64 {
	if cfg != nil && cfg.Settings != nil {
		if v, ok := totOf(cfg.Settings["tot_ml"]); ok {
			return v
		}
	}
	if v, err := strconv.ParseFloat(os.Getenv("INVENTORY_DEFAULT_TOT_ML"), 64); err == nil && v >= minTotML && v <= maxTotML {
		return v
	}
	return DefaultTotML
}

func validateTot(s map[string]any) error {
	raw, present := s["tot_ml"]
	if !present || raw == nil {
		return nil
	}
	if _, ok := totOf(raw); !ok {
		return fmt.Errorf("tot_ml must be a number of ml between %.0f and %.0f", minTotML, maxTotML)
	}
	return nil
}

func totOf(v any) (float64, bool) {
	var f float64
	switch t := v.(type) {
	case float64:
		f = t
	case int:
		f = float64(t)
	case string:
		p, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return 0, false
		}
		f = p
	default:
		return 0, false
	}
	return f, f >= minTotML && f <= maxTotML
}
