package tenantconfig

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

func TestReorderPolicyFor(t *testing.T) {
	t.Setenv("INVENTORY_REORDER_LEAD_TIME_DAYS", "10")
	if p := ReorderPolicyFor(nil); p != (ReorderPolicy{LookbackDays: 30, LeadTimeDays: 10, CoverDays: 14}) {
		t.Fatalf("platform policy = %+v", p)
	}
	cfg := &ent.TenantInventoryConfig{Settings: map[string]any{"reorder": map[string]any{"cover_days": float64(21), "lookback_days": "bad"}}}
	if p := ReorderPolicyFor(cfg); p != (ReorderPolicy{LookbackDays: 30, LeadTimeDays: 10, CoverDays: 21}) {
		t.Fatalf("tenant policy = %+v", p)
	}
}

func TestValidateReorder(t *testing.T) {
	ok := []map[string]any{
		{},
		{"reorder": map[string]any{"lookback_days": float64(60), "lead_time_days": 0, "cover_days": "7"}},
	}
	for _, s := range ok {
		if err := ValidateSettings(s); err != nil {
			t.Errorf("%v refused: %v", s, err)
		}
	}
	bad := []map[string]any{
		{"reorder": "30"},
		{"reorder": map[string]any{"lookback_days": float64(3)}},
		{"reorder": map[string]any{"cover_days": 1.5}},
	}
	for _, s := range bad {
		if err := ValidateSettings(s); err == nil {
			t.Errorf("%v accepted", s)
		}
	}
}
