package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	entapprovalaction "github.com/bengobox/inventory-service/internal/ent/approvalaction"
	entreq "github.com/bengobox/inventory-service/internal/ent/approvalrequest"
	entadj "github.com/bengobox/inventory-service/internal/ent/stockadjustment"
	"github.com/bengobox/inventory-service/internal/testutil"
)

// The adjustment note names an approver only when every adjustment under the reference was
// approved, and by the same person.
func TestAdjustmentApproverNeedsEveryRowApprovedByOnePerson(t *testing.T) {
	client := testutil.SchemaClient(t, "inv_adjapp_")
	ctx, tenant := context.Background(), uuid.New()
	h := &InventoryHandler{log: zap.NewNop(), orm: client}
	user := func(name string) uuid.UUID {
		id := uuid.New()
		client.InventoryUser.Create().SetTenantID(tenant).SetAuthServiceUserID(id).SetName(name).SetEmail(name + "@example.com").SaveX(ctx)
		return id
	}
	asha, ben := user("Asha"), user("Ben")
	row := func(ref string) {
		client.StockAdjustment.Create().SetTenantID(tenant).SetItemID(uuid.New()).SetWarehouseID(uuid.New()).
			SetQuantityBefore(5).SetQuantityChange(-1).SetQuantityAfter(4).SetReason(entadj.ReasonDamaged).
			SetReference(ref).SetAdjustedBy(uuid.New()).SaveX(ctx)
	}
	approved := func(ref string, by uuid.UUID) {
		row(ref)
		req := client.ApprovalRequest.Create().SetTenantID(tenant).SetModule(entreq.Module("stock_writeoff")).
			SetObjectID(uuid.New()).SetObjectReference(ref).SetStatus(entreq.StatusApproved).SaveX(ctx)
		client.ApprovalAction.Create().SetTenantID(tenant).SetRequestID(req.ID).SetSequence(1).
			SetApproverRole("manager").SetStatus(entapprovalaction.StatusApproved).SetActedBy(by).SaveX(ctx)
	}
	approved("ONE", asha)
	approved("SAME", asha)
	approved("SAME", asha)
	approved("MIXED", asha)
	approved("MIXED", ben)
	approved("PARTLY", asha)
	row("PARTLY")
	row("NONE")
	for ref, want := range map[string]string{"ONE": "Asha", "SAME": "Asha", "MIXED": "", "PARTLY": "", "NONE": ""} {
		if got, _ := h.adjustmentApprover(ctx, tenant, ref, false); got != want {
			t.Errorf("%s: approver %q, want %q", ref, got, want)
		}
	}
}
