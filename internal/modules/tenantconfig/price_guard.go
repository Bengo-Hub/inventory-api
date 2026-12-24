package tenantconfig

import (
	"fmt"
	"os"
	"strconv"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/modules/breakbulk"
	"github.com/bengobox/inventory-service/internal/modules/interchangeable"
)

// Platform defaults for the purchase price guard, overridable per platform with
// INVENTORY_PRICE_GUARD_WARN_FACTOR / INVENTORY_PRICE_GUARD_BLOCK_FACTOR and per tenant with the
// settings bag key price_guard: {"warn_factor": 3, "block_factor": 20}.
const (
	DefaultPriceGuardWarn  = 3.0
	DefaultPriceGuardBlock = 20.0
)

// PriceGuard holds how far a purchase price per stock unit may sit from the item's current cost
// before it needs a confirmation (Warn) or is refused as a unit error (Block). Both are ratios in
// either direction: 3 means more than 3x or less than a third.
type PriceGuard struct {
	Warn  float64
	Block float64
}

// PriceGuardFor resolves the tenant's guard: tenant settings, then platform env, then defaults.
func PriceGuardFor(cfg *ent.TenantInventoryConfig) PriceGuard {
	g := PriceGuard{
		Warn:  envFactor("INVENTORY_PRICE_GUARD_WARN_FACTOR", DefaultPriceGuardWarn),
		Block: envFactor("INVENTORY_PRICE_GUARD_BLOCK_FACTOR", DefaultPriceGuardBlock),
	}
	if cfg != nil {
		if pg, ok := cfg.Settings["price_guard"].(map[string]any); ok {
			if v, ok := factorOf(pg["warn_factor"]); ok {
				g.Warn = v
			}
			if v, ok := factorOf(pg["block_factor"]); ok {
				g.Block = v
			}
		}
	}
	if g.Block < g.Warn {
		g.Block = g.Warn
	}
	return g
}

// ValidateSettings refuses a settings bag whose known keys are malformed, so a typo cannot
// silently switch a guard off.
func ValidateSettings(s map[string]any) error {
	if err := validateTot(s); err != nil {
		return err
	}
	if err := validateReceiptSettlement(s); err != nil {
		return err
	}
	if err := validateReorder(s); err != nil {
		return err
	}
	if err := interchangeable.ValidateSetting(s); err != nil {
		return err
	}
	if err := breakbulk.ValidateSetting(s); err != nil {
		return err
	}
	if err := validateYearRecap(s); err != nil {
		return err
	}
	raw, present := s["price_guard"]
	if !present || raw == nil {
		return nil
	}
	pg, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("price_guard must be an object with warn_factor and block_factor")
	}
	for _, k := range []string{"warn_factor", "block_factor"} {
		if v, present := pg[k]; present {
			if _, ok := factorOf(v); !ok {
				return fmt.Errorf("price_guard.%s must be a number above 1", k)
			}
		}
	}
	w, wok := factorOf(pg["warn_factor"])
	b, bok := factorOf(pg["block_factor"])
	if wok && bok && b < w {
		return fmt.Errorf("price_guard.block_factor must be at least warn_factor")
	}
	return nil
}

func factorOf(v any) (float64, bool) {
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
	return f, f > 1
}

func envFactor(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil && v > 1 {
		return v
	}
	return def
}
