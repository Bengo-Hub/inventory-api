package handlers

import (
	"math"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

func centsOf(v float64) int64 { return int64(math.Round(v * 100)) }

func sumCents(vs []float64) int64 {
	var s int64
	for _, v := range vs {
		s += centsOf(v)
	}
	return s
}

func TestProrateCents_AddsUpToTheAmount(t *testing.T) {
	cases := []struct {
		name    string
		amount  float64
		weights []float64
	}{
		{"thirds", 100, []float64{1, 1, 1}},
		{"uneven costs", 1000, []float64{1160, 500, 333.33}},
		{"a cent over three lines", 0.01, []float64{1, 1, 1}},
		{"zero weight line gets nothing", 250.55, []float64{100, 0, 300}},
		{"many small lines", 99.99, []float64{0.07, 0.07, 0.07, 0.07, 0.07, 0.07, 0.07}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := prorateCents(tc.amount, tc.weights)
			if sumCents(got) != centsOf(tc.amount) {
				t.Fatalf("parts %v add up to %d cents, want %d", got, sumCents(got), centsOf(tc.amount))
			}
			for i, w := range tc.weights {
				if w <= 0 && got[i] != 0 {
					t.Fatalf("line %d has no cost but got %v", i, got[i])
				}
				if got[i] != math.Round(got[i]*100)/100 {
					t.Fatalf("line %d is not whole cents: %v", i, got[i])
				}
			}
		})
	}
	thirds := prorateCents(100, []float64{1, 1, 1})
	if thirds[0] != 33.34 || thirds[1] != 33.33 || thirds[2] != 33.33 {
		t.Fatalf("want 33.34/33.33/33.33 (first line takes the spare cent), got %v", thirds)
	}
	if got := prorateCents(0, []float64{1, 2}); got[0] != 0 || got[1] != 0 {
		t.Fatalf("nothing to spread, got %v", got)
	}
}

func TestSettlementLinesFromEvent_GrossIncludesExclusiveVAT(t *testing.T) {
	item := uuid.New()
	lines := settlementLinesFromEvent([]map[string]any{
		{"item_id": item, "po_line_id": "pl-1", "line_total": 1000.0, "tax_amount": 160.0, "tax_inclusive": false},
		{"item_id": "item-2", "line_total": 1160.0, "tax_amount": 160.0, "tax_inclusive": true},
		{"item_id": "item-3", "line_total": 99.999},
	})
	if lines[0].Gross != 1160 || lines[0].ItemID != item.String() || lines[0].POLineID != "pl-1" {
		t.Fatalf("exclusive VAT line: %+v", lines[0])
	}
	if lines[1].Gross != 1160 {
		t.Fatalf("inclusive VAT line keeps its total: %+v", lines[1])
	}
	if lines[2].Gross != 100 {
		t.Fatalf("rounded to the cent: %+v", lines[2])
	}
}

func TestBuildGRNSettlementPayload_Lines(t *testing.T) {
	lines := []settlementLine{
		{POLineID: "pl-1", ItemID: "i-1", Gross: 1160},
		{POLineID: "pl-2", ItemID: "i-2", Gross: 500.5},
		{ItemID: "i-3", Gross: 20},
	}
	p := buildGRNSettlementPayload(&grnSettlementInput{
		AccountID: "acc", Method: "mpesa_manual", Reference: "TL2XQ8ABCD", PaidLines: []string{"pl-2", "i-3"},
	}, lines)
	if p["mode"] != "lines" || p["amount"] != 520.5 || p["reference"] != "TL2XQ8ABCD" || p["account_id"] != "acc" {
		t.Fatalf("unexpected payload %v", p)
	}
	paid := p["lines"].([]map[string]any)
	if len(paid) != 2 || paid[0]["po_line_id"] != "pl-2" || paid[1]["item_id"] != "i-3" {
		t.Fatalf("want the two ticked lines, got %v", paid)
	}
	if _, has := paid[1]["po_line_id"]; has {
		t.Fatalf("a line without a PO line carries no po_line_id: %v", paid[1])
	}
}

func TestBuildGRNSettlementPayload_AmountProratedToTheCent(t *testing.T) {
	lines := []settlementLine{
		{POLineID: "pl-1", ItemID: "i-1", Gross: 1160},
		{POLineID: "pl-2", ItemID: "i-2", Gross: 500},
		{POLineID: "pl-3", ItemID: "i-3", Gross: 333.33},
	}
	amount := 1000.0
	p := buildGRNSettlementPayload(&grnSettlementInput{AccountID: "acc", Method: "cash", Amount: &amount}, lines)
	if p["mode"] != "amount" || p["amount"] != 1000.0 {
		t.Fatalf("unexpected payload %v", p)
	}
	paid := p["lines"].([]map[string]any)
	parts := make([]float64, 0, len(paid))
	for _, l := range paid {
		parts = append(parts, l["amount"].(float64))
	}
	if len(parts) != 3 || sumCents(parts) != 100000 {
		t.Fatalf("prorated lines %v must add up to 1000.00", parts)
	}

	// Paying more than the receipt is worth pays the receipt, no more.
	over := 5000.0
	p = buildGRNSettlementPayload(&grnSettlementInput{AccountID: "acc", Method: "cash", Amount: &over}, lines)
	if p["amount"] != 1993.33 {
		t.Fatalf("want the amount capped at the receipt total 1993.33, got %v", p["amount"])
	}
}

func TestValidateGRNSettlement(t *testing.T) {
	on := tenantconfig.ReceiptSettlement{AutoSettleOnReceipt: true}
	poLine := uuid.New()
	item := uuid.New()
	lines := []grnLinePayload{{PurchaseOrderLineID: &poLine, ItemID: item, QuantityReceived: 1}}
	acct := uuid.New().String()
	amt := 100.0
	zero := 0.0

	cases := []struct {
		name    string
		in      grnSettlementInput
		setting tenantconfig.ReceiptSettlement
		code    string
	}{
		{"setting off", grnSettlementInput{AccountID: acct, Method: "cash", Amount: &amt}, tenantconfig.ReceiptSettlement{}, "AUTO_SETTLE_OFF"},
		{"no account", grnSettlementInput{Method: "cash", Amount: &amt}, on, "SETTLEMENT_ACCOUNT_REQUIRED"},
		{"online method", grnSettlementInput{AccountID: acct, Method: "mpesa_b2c", Amount: &amt}, on, "SETTLEMENT_METHOD_INVALID"},
		{"mpesa code missing", grnSettlementInput{AccountID: acct, Method: "mpesa_manual", Amount: &amt}, on, "SETTLEMENT_REFERENCE_REQUIRED"},
		{"bank ref missing", grnSettlementInput{AccountID: acct, Method: "bank_transfer", Amount: &amt}, on, "SETTLEMENT_REFERENCE_REQUIRED"},
		{"zero amount", grnSettlementInput{AccountID: acct, Method: "cash", Amount: &zero}, on, "SETTLEMENT_AMOUNT_INVALID"},
		{"no line ticked", grnSettlementInput{AccountID: acct, Method: "cash", PaidLines: []string{uuid.New().String()}}, on, "SETTLEMENT_LINES_REQUIRED"},
		{"cash by amount", grnSettlementInput{AccountID: acct, Method: "cash", Amount: &amt}, on, ""},
		{"ticked by PO line", grnSettlementInput{AccountID: acct, Method: "CASH", PaidLines: []string{poLine.String()}}, on, ""},
		{"ticked by item", grnSettlementInput{AccountID: acct, Method: "bank_transfer", Reference: "FT1", PaidLines: []string{item.String()}}, on, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			code, _ := validateGRNSettlement(&in, tc.setting, lines)
			if code != tc.code {
				t.Fatalf("want %q, got %q", tc.code, code)
			}
		})
	}
}

func TestGRNSettlementMetadataRoundTrip(t *testing.T) {
	amt := 1234.567
	in := &grnSettlementInput{AccountID: "acc", Method: "cash", Amount: &amt}
	back := grnSettlementFromMetadata(map[string]any{grnSettlementMetaKey: in.metadata()})
	if back == nil || back.Amount == nil || *back.Amount != 1234.57 || back.Method != "cash" {
		t.Fatalf("amount round trip: %+v", back)
	}
	in = &grnSettlementInput{AccountID: "acc", Method: "mpesa_manual", Reference: "TL2", PaidLines: []string{"a", "b"}}
	back = grnSettlementFromMetadata(map[string]any{grnSettlementMetaKey: in.metadata()})
	if back == nil || back.Amount != nil || len(back.PaidLines) != 2 || back.Reference != "TL2" {
		t.Fatalf("lines round trip: %+v", back)
	}
	if grnSettlementFromMetadata(nil) != nil {
		t.Fatalf("no metadata, no settlement")
	}
}
