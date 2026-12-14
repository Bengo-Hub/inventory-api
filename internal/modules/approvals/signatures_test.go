package approvals

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/ent"
)

// A signature record written after approval must not make the gate treat the request as a
// different submission (that would cancel an approved, not yet executed request).
func TestSameSubmissionIgnoresSignatureRecords(t *testing.T) {
	stored := &ent.ApprovalRequest{
		Amount: 500,
		Payload: map[string]any{
			"sku":        "A-1",
			"adjustment": float64(-4),
			SignaturesPayloadKey: map[string]any{
				"1": map[string]any{"user_id": "u1", "version": "v3", "signed_at": "2026-12-14T10:00:00Z"},
			},
		},
	}
	if !sameSubmission(stored, 500, map[string]any{"sku": "A-1", "adjustment": -4}) {
		t.Fatal("signature record changed the submission identity")
	}
	if sameSubmission(stored, 500, map[string]any{"sku": "A-1", "adjustment": -5}) {
		t.Fatal("a real payload change was not detected")
	}
}

func TestSignatureOnlyPayloadMatchesEmptySubmission(t *testing.T) {
	stored := &ent.ApprovalRequest{Amount: 10, Payload: map[string]any{
		SignaturesPayloadKey: map[string]any{"2": map[string]any{"user_id": "u2", "version": "v1"}},
	}}
	if !sameSubmission(stored, 10, nil) {
		t.Fatal("document without payload no longer matches its request")
	}
}

func TestApproverSignaturesParse(t *testing.T) {
	req := &ent.ApprovalRequest{Payload: map[string]any{
		SignaturesPayloadKey: map[string]any{
			"1":   map[string]any{"user_id": "u1", "version": "v3", "key": "inventory/t/signatures/approvals/u1/h.png", "signed_at": "t"},
			"bad": map[string]any{"user_id": "x"},
			"2":   "not a map",
		},
	}}
	got := ApproverSignatures(req)
	if len(got) != 1 || got[1].Version != "v3" || got[1].UserID != "u1" || got[1].Key == "" {
		t.Fatalf("got %+v", got)
	}
	if len(ApproverSignatures(nil)) != 0 {
		t.Fatal("nil request should give no records")
	}
}
