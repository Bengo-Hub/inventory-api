package handlers

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

func boolPtr(v bool) *bool { return &v }

// The settings page resends every toggle on save. Only turning a locked toggle on is refused, so
// a downgraded tenant whose stored toggle is still on can keep saving its other settings.
func TestLockedSettingEnable(t *testing.T) {
	none := func(string) bool { return false }
	all := func(string) bool { return true }

	cases := []struct {
		name    string
		input   updateInventorySettingsInput
		stored  ent.TenantInventoryConfig
		enabled func(string) bool
		want    string
	}{
		{
			name:    "turning a locked toggle on is refused",
			input:   updateInventorySettingsInput{EnableLowStockNotifications: boolPtr(true)},
			enabled: none,
			want:    "stock_alerts",
		},
		{
			name:    "resending a stored true toggle after a downgrade is allowed",
			input:   updateInventorySettingsInput{EnableLowStockNotifications: boolPtr(true), EnableLotTracking: boolPtr(true)},
			stored:  ent.TenantInventoryConfig{EnableLowStockNotifications: true, EnableLotTracking: true},
			enabled: none,
		},
		{
			name:    "resending false toggles is allowed",
			input:   updateInventorySettingsInput{EnableExpiryTracking: boolPtr(false), PerOutletPricingEnabled: boolPtr(false)},
			enabled: none,
		},
		{
			name:    "turning a stored true toggle off is allowed",
			input:   updateInventorySettingsInput{BatchPeriodPricingEnabled: boolPtr(false)},
			stored:  ent.TenantInventoryConfig{BatchPeriodPricingEnabled: true},
			enabled: none,
		},
		{
			name:    "a plan with the feature may turn it on",
			input:   updateInventorySettingsInput{EnableExpiryNotifications: boolPtr(true)},
			enabled: all,
		},
		{
			name: "the newly enabled toggle is reported, not the one already on",
			input: updateInventorySettingsInput{
				EnableLowStockNotifications: boolPtr(true),
				PerOutletPricingEnabled:     boolPtr(true),
			},
			stored:  ent.TenantInventoryConfig{EnableLowStockNotifications: true},
			enabled: none,
			want:    "multi_branch_pricing",
		},
		{
			name:    "turning pay-on-receipt on needs receipt_auto_settle",
			input:   updateInventorySettingsInput{Settings: map[string]any{"receipt_settlement": map[string]any{"auto_settle_on_receipt": true}}},
			enabled: none,
			want:    "receipt_auto_settle",
		},
		{
			name:  "pay-on-receipt already on keeps saving after a downgrade",
			input: updateInventorySettingsInput{Settings: map[string]any{"receipt_settlement": map[string]any{"auto_settle_on_receipt": true, "default_method": "cash"}}},
			stored: ent.TenantInventoryConfig{Settings: map[string]any{
				"receipt_settlement": map[string]any{"auto_settle_on_receipt": true},
			}},
			enabled: none,
		},
		{
			name:    "turning pay-on-receipt off is allowed",
			input:   updateInventorySettingsInput{Settings: map[string]any{"receipt_settlement": map[string]any{"auto_settle_on_receipt": false}}},
			enabled: none,
		},
		{
			name:    "own price guard factors need purchase_price_guard",
			input:   updateInventorySettingsInput{Settings: map[string]any{"price_guard": map[string]any{"warn_factor": 4.0}}},
			enabled: none,
			want:    "purchase_price_guard",
		},
		{
			name:    "clearing the price guard factors is allowed",
			input:   updateInventorySettingsInput{Settings: map[string]any{"price_guard": nil}},
			stored:  ent.TenantInventoryConfig{Settings: map[string]any{"price_guard": map[string]any{"warn_factor": 4.0}}},
			enabled: none,
		},
		{
			name:    "resending the stored price guard factors is allowed",
			input:   updateInventorySettingsInput{Settings: map[string]any{"price_guard": map[string]any{"warn_factor": 4.0}}},
			stored:  ent.TenantInventoryConfig{Settings: map[string]any{"price_guard": map[string]any{"warn_factor": 4.0}}},
			enabled: none,
		},
		{
			name:    "a plan with both may change both",
			input:   updateInventorySettingsInput{Settings: map[string]any{"price_guard": map[string]any{"warn_factor": 5.0}, "receipt_settlement": map[string]any{"auto_settle_on_receipt": true}}},
			enabled: all,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := tc.stored
			if got := lockedSettingEnable(tc.input, &stored, tc.enabled); got != tc.want {
				t.Fatalf("lockedSettingEnable = %q, want %q", got, tc.want)
			}
		})
	}
}
