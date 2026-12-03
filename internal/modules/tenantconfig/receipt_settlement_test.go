package tenantconfig

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

func TestReceiptSettlementFor(t *testing.T) {
	if got := ReceiptSettlementFor(nil); got.AutoSettleOnReceipt {
		t.Fatalf("off by default")
	}
	cfg := &ent.TenantInventoryConfig{Settings: map[string]any{ReceiptSettlementKey: map[string]any{
		"auto_settle_on_receipt": true, "default_account_id": "4f1c1d7e-8d1a-4c55-9a51-2f0b6f0a1b2c", "default_method": "cash",
	}}}
	got := ReceiptSettlementFor(cfg)
	if !got.AutoSettleOnReceipt || got.DefaultMethod != "cash" || got.DefaultAccountID == "" {
		t.Fatalf("tenant value not read: %+v", got)
	}
}

func TestValidateReceiptSettlement(t *testing.T) {
	ok := []map[string]any{
		{ReceiptSettlementKey: map[string]any{"auto_settle_on_receipt": true}},
		{ReceiptSettlementKey: map[string]any{"auto_settle_on_receipt": false, "default_account_id": "", "default_method": ""}},
		{ReceiptSettlementKey: map[string]any{"default_account_id": "4f1c1d7e-8d1a-4c55-9a51-2f0b6f0a1b2c", "default_method": "mpesa_manual"}},
		{ReceiptSettlementKey: nil},
	}
	for _, s := range ok {
		if err := ValidateSettings(s); err != nil {
			t.Fatalf("%v: unexpected error %v", s, err)
		}
	}
	bad := []map[string]any{
		{ReceiptSettlementKey: true},
		{ReceiptSettlementKey: map[string]any{"auto_settle_on_receipt": "yes"}},
		{ReceiptSettlementKey: map[string]any{"default_account_id": "cash-drawer"}},
		{ReceiptSettlementKey: map[string]any{"default_method": "mpesa_b2c"}},
	}
	for _, s := range bad {
		if err := ValidateSettings(s); err == nil {
			t.Fatalf("%v: want an error", s)
		}
	}
}
