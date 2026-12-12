package tenantconfig

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

func TestPriceGuardFor(t *testing.T) {
	t.Setenv("INVENTORY_PRICE_GUARD_WARN_FACTOR", "")
	t.Setenv("INVENTORY_PRICE_GUARD_BLOCK_FACTOR", "")

	if g := PriceGuardFor(nil); g.Warn != DefaultPriceGuardWarn || g.Block != DefaultPriceGuardBlock {
		t.Fatalf("defaults: got %+v", g)
	}

	cfg := &ent.TenantInventoryConfig{Settings: map[string]any{
		"price_guard": map[string]any{"warn_factor": 4.0, "block_factor": "50"},
	}}
	if g := PriceGuardFor(cfg); g.Warn != 4 || g.Block != 50 {
		t.Fatalf("tenant override: got %+v", g)
	}

	t.Setenv("INVENTORY_PRICE_GUARD_WARN_FACTOR", "2")
	if g := PriceGuardFor(nil); g.Warn != 2 {
		t.Fatalf("platform env: got %+v", g)
	}

	// A block factor under the warn factor is lifted to it, never below.
	cfg.Settings["price_guard"] = map[string]any{"warn_factor": 10.0, "block_factor": 5.0}
	if g := PriceGuardFor(cfg); g.Block != 10 {
		t.Fatalf("block below warn: got %+v", g)
	}
}

func TestValidateSettings(t *testing.T) {
	ok := []map[string]any{
		{},
		{"price_guard": nil},
		{"price_guard": map[string]any{"warn_factor": 3.0, "block_factor": 20.0}},
		{"other": "x"},
		{"interchangeable_items": map[string]any{"enabled": true}},
	}
	for _, s := range ok {
		if err := ValidateSettings(s); err != nil {
			t.Fatalf("%v: unexpected error %v", s, err)
		}
	}
	bad := []map[string]any{
		{"price_guard": "3"},
		{"price_guard": map[string]any{"warn_factor": 0.5}},
		{"price_guard": map[string]any{"block_factor": "x"}},
		{"price_guard": map[string]any{"warn_factor": 10.0, "block_factor": 5.0}},
		{"interchangeable_items": map[string]any{"enabled": "yes"}},
	}
	for _, s := range bad {
		if err := ValidateSettings(s); err == nil {
			t.Fatalf("%v: want an error", s)
		}
	}
}
