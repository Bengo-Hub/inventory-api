package tenantconfig

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

func TestTotMLFor(t *testing.T) {
	t.Setenv("INVENTORY_DEFAULT_TOT_ML", "")
	if got := TotMLFor(nil); got != 30 {
		t.Fatalf("default: got %v, want 30", got)
	}
	if got := TotMLFor(&ent.TenantInventoryConfig{Settings: map[string]any{"tot_ml": 25.0}}); got != 25 {
		t.Fatalf("tenant value: got %v, want 25", got)
	}
	if got := TotMLFor(&ent.TenantInventoryConfig{Settings: map[string]any{"tot_ml": "35"}}); got != 35 {
		t.Fatalf("tenant string value: got %v, want 35", got)
	}
	if got := TotMLFor(&ent.TenantInventoryConfig{Settings: map[string]any{"tot_ml": 500.0}}); got != 30 {
		t.Fatalf("out of range falls back: got %v", got)
	}
	t.Setenv("INVENTORY_DEFAULT_TOT_ML", "25")
	if got := TotMLFor(nil); got != 25 {
		t.Fatalf("platform env: got %v, want 25", got)
	}
}

func TestValidateTot(t *testing.T) {
	if err := ValidateSettings(map[string]any{"tot_ml": 30.0}); err != nil {
		t.Fatalf("valid tot refused: %v", err)
	}
	if err := ValidateSettings(map[string]any{"tot_ml": 3.0}); err == nil {
		t.Fatal("a 3 ml tot must be refused")
	}
	if err := ValidateSettings(map[string]any{"tot_ml": "lots"}); err == nil {
		t.Fatal("a non-number tot must be refused")
	}
}
