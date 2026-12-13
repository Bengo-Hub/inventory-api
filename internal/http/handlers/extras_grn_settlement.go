package handlers

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strings"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
	"github.com/bengobox/inventory-service/internal/platform/treasury"
)

// Pay suppliers on receipt ("Settle now"). With the tenant setting receipt_settlement
// .auto_settle_on_receipt on, the goods receipt dialog records that the supplier was paid when the
// goods arrived: from which treasury account, by which method, with which reference, and for which
// lines (or how much). The instruction is kept on the draft receipt (goods_receipts.metadata
// "settlement") and sent on goods_receipt.posted as "settlement"; treasury creates the bill as
// usual and pays it through its normal bill payment path. A payment treasury cannot make (a reused
// reference, a bill held for review) leaves the bill open with settle_error, shown on the receipt
// through GET /inventory/goods-receipts/{id}/bill.

// grnSettlementMetaKey is the goods_receipts.metadata key holding the instruction.
const grnSettlementMetaKey = "settlement"

// grnSettlementInput is the "Settle now" section of a goods receipt. Amount set means the amount
// paid, spread over the received lines by their cost; otherwise PaidLines lists the lines paid in
// full (each a purchase order line id, or the item id for a line without one).
type grnSettlementInput struct {
	AccountID string   `json:"account_id"`
	Method    string   `json:"method"`
	Reference string   `json:"reference,omitempty"`
	Amount    *float64 `json:"amount,omitempty"`
	PaidLines []string `json:"paid_lines,omitempty"`
}

// settlementTreasury is what the receipt settlement endpoints read from treasury.
type settlementTreasury interface {
	ListSettlementAccounts(ctx context.Context, tenantID uuid.UUID) ([]treasury.SettlementAccount, error)
	BillsForSources(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]treasury.SourceBill, error)
}

// SetSettlementTreasury wires treasury for the settlement account list and the receipt's bill state.
func (h *InventoryExtrasHandler) SetSettlementTreasury(t settlementTreasury) { h.settleTreasury = t }

// validateGRNSettlement checks a receipt's settlement against the tenant setting and the receipt's
// own lines. It returns an error code and message, or "" when the instruction is fine.
func validateGRNSettlement(in *grnSettlementInput, setting tenantconfig.ReceiptSettlement, lines []grnLinePayload) (string, string) {
	if !setting.AutoSettleOnReceipt {
		return "AUTO_SETTLE_OFF", "Paying suppliers on receipt is turned off for this business. Turn on auto-settle first."
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.Method = strings.ToLower(strings.TrimSpace(in.Method))
	in.Reference = strings.TrimSpace(in.Reference)
	if _, err := uuid.Parse(in.AccountID); err != nil {
		return "SETTLEMENT_ACCOUNT_REQUIRED", "Choose the account the supplier was paid from."
	}
	if !tenantconfig.ReceiptSettlementMethods[in.Method] {
		return "SETTLEMENT_METHOD_INVALID", "Choose how the supplier was paid: cash, M-PESA sent by hand, bank transfer or another offline method."
	}
	if tenantconfig.ReceiptSettlementNeedsReference[in.Method] && in.Reference == "" {
		return "SETTLEMENT_REFERENCE_REQUIRED", "Enter the payment reference: the M-PESA code or the bank reference."
	}
	if in.Amount != nil {
		if *in.Amount <= 0 || math.IsNaN(*in.Amount) || math.IsInf(*in.Amount, 0) {
			return "SETTLEMENT_AMOUNT_INVALID", "The amount paid must be above zero."
		}
		in.PaidLines = nil
		return "", ""
	}
	known := make(map[string]bool, len(lines)*2)
	for _, l := range lines {
		if l.PurchaseOrderLineID != nil {
			known[l.PurchaseOrderLineID.String()] = true
		}
		known[l.ItemID.String()] = true
	}
	paid := make([]string, 0, len(in.PaidLines))
	for _, id := range in.PaidLines {
		if id = strings.TrimSpace(id); id != "" && known[id] {
			paid = append(paid, id)
		}
	}
	if len(paid) == 0 {
		return "SETTLEMENT_LINES_REQUIRED", "Tick at least one received line that was paid, or untick Settle now."
	}
	in.PaidLines = paid
	return "", ""
}

// metadata is the instruction as stored on the receipt.
func (in *grnSettlementInput) metadata() map[string]any {
	m := map[string]any{"account_id": in.AccountID, "method": in.Method}
	if in.Reference != "" {
		m["reference"] = in.Reference
	}
	if in.Amount != nil {
		m["amount"] = roundCents(*in.Amount)
	} else {
		lines := make([]any, 0, len(in.PaidLines))
		for _, id := range in.PaidLines {
			lines = append(lines, id)
		}
		m["paid_lines"] = lines
	}
	return m
}

// grnSettlementFromMetadata reads the instruction back from a receipt's metadata.
func grnSettlementFromMetadata(meta map[string]any) *grnSettlementInput {
	raw, ok := meta[grnSettlementMetaKey].(map[string]any)
	if !ok {
		return nil
	}
	in := &grnSettlementInput{}
	in.AccountID, _ = raw["account_id"].(string)
	in.Method, _ = raw["method"].(string)
	in.Reference, _ = raw["reference"].(string)
	if v, ok := raw["amount"].(float64); ok {
		in.Amount = &v
	}
	if ids, ok := raw["paid_lines"].([]any); ok {
		for _, v := range ids {
			if s, ok := v.(string); ok {
				in.PaidLines = append(in.PaidLines, s)
			}
		}
	}
	if in.AccountID == "" || in.Method == "" {
		return nil
	}
	return in
}

// settlementLine is one received line as the bill will carry it.
type settlementLine struct {
	POLineID string
	ItemID   string
	Gross    float64
}

// settlementLinesFromEvent reads the posted event's lines: the bill line total is line_total plus
// its input VAT when the price was without VAT (treasury bills net plus tax).
func settlementLinesFromEvent(lines []map[string]any) []settlementLine {
	out := make([]settlementLine, 0, len(lines))
	for _, l := range lines {
		total, _ := l["line_total"].(float64)
		tax, _ := l["tax_amount"].(float64)
		inclusive, _ := l["tax_inclusive"].(bool)
		gross := roundCents(total)
		if !inclusive {
			gross = roundCents(gross + roundCents(tax))
		}
		sl := settlementLine{Gross: gross}
		sl.POLineID, _ = l["po_line_id"].(string)
		switch id := l["item_id"].(type) {
		case uuid.UUID:
			sl.ItemID = id.String()
		case string:
			sl.ItemID = id
		}
		out = append(out, sl)
	}
	return out
}

// buildGRNSettlementPayload is the "settlement" object of goods_receipt.posted:
//
//	{account_id, method, reference, mode: "lines"|"amount", amount, lines: [{po_line_id, item_id, amount}]}
//
// In lines mode the ticked lines are paid at their bill amount; in amount mode the amount paid
// (never more than the receipt's total) is spread over the lines by their cost, to the cent, so the
// lines always add up to the amount. Treasury pays amount (or the whole bill when it covers it).
func buildGRNSettlementPayload(in *grnSettlementInput, lines []settlementLine) map[string]any {
	out := map[string]any{"account_id": in.AccountID, "method": in.Method}
	if in.Reference != "" {
		out["reference"] = in.Reference
	}
	payLines := make([]map[string]any, 0, len(lines))
	lineOut := func(l settlementLine, amount float64) map[string]any {
		m := map[string]any{"item_id": l.ItemID, "amount": amount}
		if l.POLineID != "" {
			m["po_line_id"] = l.POLineID
		}
		return m
	}
	if in.Amount != nil {
		total := 0.0
		weights := make([]float64, len(lines))
		for i, l := range lines {
			weights[i] = l.Gross
			total += l.Gross
		}
		amount := roundCents(math.Min(*in.Amount, roundCents(total)))
		for i, a := range prorateCents(amount, weights) {
			if a > 0 {
				payLines = append(payLines, lineOut(lines[i], a))
			}
		}
		out["mode"] = "amount"
		out["amount"] = amount
		out["lines"] = payLines
		return out
	}
	paid := make(map[string]bool, len(in.PaidLines))
	for _, id := range in.PaidLines {
		paid[id] = true
	}
	cents := int64(0)
	for _, l := range lines {
		if (l.POLineID != "" && paid[l.POLineID]) || (l.POLineID == "" && paid[l.ItemID]) {
			payLines = append(payLines, lineOut(l, l.Gross))
			cents += int64(math.Round(l.Gross * 100))
		}
	}
	out["mode"] = "lines"
	out["amount"] = float64(cents) / 100
	out["lines"] = payLines
	return out
}

// roundCents rounds money to the cent, the unit a bill and its payments are kept in.
func roundCents(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

// prorateCents spreads amount over weights in whole cents, largest remainder first, so the parts
// always add up to the amount exactly. Lines with no weight get nothing.
func prorateCents(amount float64, weights []float64) []float64 {
	out := make([]float64, len(weights))
	cents := int64(math.Round(amount * 100))
	totalW := 0.0
	for _, w := range weights {
		if w > 0 {
			totalW += w
		}
	}
	if cents <= 0 || totalW <= 0 {
		return out
	}
	type remainder struct {
		i    int
		frac float64
	}
	parts := make([]int64, len(weights))
	rems := make([]remainder, 0, len(weights))
	allocated := int64(0)
	for i, w := range weights {
		if w <= 0 {
			continue
		}
		exact := float64(cents) * w / totalW
		whole := math.Floor(exact)
		parts[i] = int64(whole)
		allocated += parts[i]
		rems = append(rems, remainder{i: i, frac: exact - whole})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].frac > rems[b].frac })
	for k := 0; allocated < cents && len(rems) > 0; k = (k + 1) % len(rems) {
		parts[rems[k].i]++
		allocated++
	}
	for i, p := range parts {
		out[i] = float64(p) / 100
	}
	return out
}

// ListSettlementAccounts handles GET /inventory/settlement-accounts: the treasury accounts a
// supplier can be paid from on receipt (cash first), with the tenant's pay-on-receipt setting.
func (h *InventoryExtrasHandler) ListSettlementAccounts(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	setting := tenantconfig.ReceiptSettlementFor(tenantconfig.Get(r.Context(), h.orm, tenantID))
	resp := map[string]any{
		"data":                   []treasury.SettlementAccount{},
		"auto_settle_on_receipt": setting.AutoSettleOnReceipt && receiptAutoSettleAllowed(r),
		"default_account_id":     setting.DefaultAccountID,
		"default_method":         setting.DefaultMethod,
	}
	if h.settleTreasury == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	accounts, err := h.settleTreasury.ListSettlementAccounts(r.Context(), tenantID)
	if err != nil {
		h.log.Warn("list settlement accounts failed", zap.Error(err))
		writeError(w, http.StatusBadGateway, "ACCOUNTS_UNAVAILABLE", "Could not load the payment accounts from treasury")
		return
	}
	if accounts != nil {
		resp["data"] = accounts
	}
	writeJSON(w, http.StatusOK, resp)
}

// GetGoodsReceiptBill handles GET /inventory/goods-receipts/{grnID}/bill: the supplier bill
// treasury raised for this receipt, with what was paid and settle_error when a payment asked for
// on receipt did not go through. {"bill": null} until treasury has billed it.
func (h *InventoryExtrasHandler) GetGoodsReceiptBill(w http.ResponseWriter, r *http.Request) {
	tenantID, g, ok := h.loadGRN(w, r)
	if !ok {
		return
	}
	if h.settleTreasury == nil {
		writeJSON(w, http.StatusOK, map[string]any{"bill": nil})
		return
	}
	bills, err := h.settleTreasury.BillsForSources(r.Context(), tenantID, []uuid.UUID{g.ID})
	if err != nil {
		h.log.Warn("goods receipt bill lookup failed", zap.String("grn", g.GrnNumber), zap.Error(err))
		writeError(w, http.StatusBadGateway, "BILL_UNAVAILABLE", "Could not load the supplier bill from treasury")
		return
	}
	if len(bills) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"bill": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bill": bills[0]})
}

// receiptAutoSettleAllowed reports whether the caller's plan includes paying suppliers on receipt.
// Gating-exempt tenants pass (FeatureEnabled); a call without claims (S2S) is not a user's receipt
// and passes too.
func receiptAutoSettleAllowed(r *http.Request) bool {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil {
		return true
	}
	return claims.FeatureEnabled("receipt_auto_settle")
}
