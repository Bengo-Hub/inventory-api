package tenantconfig

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
)

// ReceiptSettlementKey is the settings bag key for paying suppliers on goods receipt:
//
//	"receipt_settlement": {"auto_settle_on_receipt": true, "default_account_id": "<treasury bank account id>", "default_method": "cash"}
//
// Off by default. When on, the goods receipt dialog offers "Settle now" (ticked by default) and the
// receipt's goods_receipt.posted event carries the payment, which treasury records against the
// bill through its normal bill payment path. The account is a treasury bank_accounts id; treasury
// owns the account and checks it when paying.
const ReceiptSettlementKey = "receipt_settlement"

// ReceiptSettlement is the tenant's pay-on-receipt setting.
type ReceiptSettlement struct {
	AutoSettleOnReceipt bool
	DefaultAccountID    string
	DefaultMethod       string
}

// ReceiptSettlementMethods are the offline payment methods a receipt can be settled with. Online
// payouts are dispatched by treasury and are never recorded from a receipt.
var ReceiptSettlementMethods = map[string]bool{
	"cash": true, "mpesa_manual": true, "bank_transfer": true, "bank": true, "cheque": true,
	"card": true, "mtn_momo_manual": true, "airtel_money_manual": true, "other_manual": true,
}

// ReceiptSettlementNeedsReference lists the methods whose payment reference (the M-PESA code, the
// bank or cheque reference) must be entered; treasury refuses a reused one.
var ReceiptSettlementNeedsReference = map[string]bool{
	"mpesa_manual": true, "bank_transfer": true, "bank": true, "cheque": true,
}

// ReceiptSettlementFor reads the tenant's setting; everything is off or empty when unset.
func ReceiptSettlementFor(cfg *ent.TenantInventoryConfig) ReceiptSettlement {
	var out ReceiptSettlement
	if cfg == nil || cfg.Settings == nil {
		return out
	}
	rs, ok := cfg.Settings[ReceiptSettlementKey].(map[string]any)
	if !ok {
		return out
	}
	out.AutoSettleOnReceipt, _ = rs["auto_settle_on_receipt"].(bool)
	out.DefaultAccountID, _ = rs["default_account_id"].(string)
	out.DefaultMethod, _ = rs["default_method"].(string)
	return out
}

func validateReceiptSettlement(s map[string]any) error {
	raw, present := s[ReceiptSettlementKey]
	if !present || raw == nil {
		return nil
	}
	rs, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be an object with auto_settle_on_receipt, default_account_id and default_method", ReceiptSettlementKey)
	}
	if v, present := rs["auto_settle_on_receipt"]; present {
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s.auto_settle_on_receipt must be true or false", ReceiptSettlementKey)
		}
	}
	if v, present := rs["default_account_id"]; present && v != nil {
		str, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s.default_account_id must be a treasury account id", ReceiptSettlementKey)
		}
		if str = strings.TrimSpace(str); str != "" {
			if _, err := uuid.Parse(str); err != nil {
				return fmt.Errorf("%s.default_account_id must be a treasury account id", ReceiptSettlementKey)
			}
		}
	}
	if v, present := rs["default_method"]; present && v != nil {
		str, ok := v.(string)
		if !ok || (str != "" && !ReceiptSettlementMethods[str]) {
			return fmt.Errorf("%s.default_method must be an offline payment method such as cash, mpesa_manual or bank_transfer", ReceiptSettlementKey)
		}
	}
	return nil
}
