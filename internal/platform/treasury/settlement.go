package treasury

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// SettlementAccount is a treasury account money can be paid out of when a goods receipt is settled
// on receipt: an active cash, bank or mobile money account (treasury bank_accounts).
type SettlementAccount struct {
	ID            string `json:"id"`
	AccountType   string `json:"account_type"`
	AccountName   string `json:"account_name"`
	BankName      string `json:"bank_name,omitempty"`
	AccountNumber string `json:"account_number,omitempty"`
	Currency      string `json:"currency"`
	// DefaultPaymentMethods are the methods treasury already defaults to this account, so the
	// receipt dialog can preselect the account that matches the chosen method.
	DefaultPaymentMethods []string `json:"default_payment_methods,omitempty"`
}

// settlementAccountTypes are the offline account kinds a receipt can be settled from.
var settlementAccountTypes = map[string]bool{"cash": true, "bank": true, "mobile_money": true}

// ListSettlementAccounts returns the tenant's offline settlement accounts from treasury
// (GET /s2s/{tenant}/bank-accounts, company accounts only), cash first. Empty when treasury is
// not configured.
func (c *Client) ListSettlementAccounts(ctx context.Context, tenantID uuid.UUID) ([]SettlementAccount, error) {
	if !c.Enabled() {
		return []SettlementAccount{}, nil
	}
	body, err := c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/bank-accounts", c.baseURL, tenantID.String()))
	if err != nil {
		return nil, fmt.Errorf("treasury: list settlement accounts: %w", err)
	}
	var resp struct {
		BankAccounts []struct {
			SettlementAccount
			IsActive bool `json:"is_active"`
			Personal bool `json:"personal"`
		} `json:"bank_accounts"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("treasury: decode settlement accounts: %w", err)
	}
	cash, rest := []SettlementAccount{}, []SettlementAccount{}
	for _, a := range resp.BankAccounts {
		if !a.IsActive || a.Personal || !settlementAccountTypes[a.AccountType] {
			continue
		}
		if a.AccountType == "cash" {
			cash = append(cash, a.SettlementAccount)
		} else {
			rest = append(rest, a.SettlementAccount)
		}
	}
	return append(cash, rest...), nil
}

// SourceBill is the payment state of a bill treasury raised from one of inventory's documents
// (a goods receipt), from GET /s2s/{tenant}/ap/bills/by-source.
type SourceBill struct {
	SourceReferenceID string     `json:"source_reference_id"`
	BillID            string     `json:"bill_id"`
	BillNumber        string     `json:"bill_number"`
	Status            string     `json:"status"`
	TotalAmount       flexString `json:"total_amount"`
	AmountPaid        flexString `json:"amount_paid"`
	// SettleError says why the payment asked for on receipt (or the supplier's auto-pay) did not
	// go through; the bill stays open in treasury.
	SettleError string `json:"settle_error,omitempty"`
}

// BillsForSources returns the bills treasury raised from the given inventory document ids.
func (c *Client) BillsForSources(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]SourceBill, error) {
	if !c.Enabled() || len(ids) == 0 {
		return nil, nil
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, id.String())
	}
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ap/bills/by-source?source_service=inventory&ids=%s",
		c.baseURL, tenantID.String(), url.QueryEscape(strings.Join(parts, ",")))
	body, err := c.getRaw(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("treasury: bills by source: %w", err)
	}
	var resp struct {
		Data []SourceBill `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("treasury: decode bills by source: %w", err)
	}
	return resp.Data, nil
}
