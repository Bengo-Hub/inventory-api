package handlers

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	entpoline "github.com/bengobox/inventory-service/internal/ent/purchaseorderline"
	entreq "github.com/bengobox/inventory-service/internal/ent/requisition"
	entreqline "github.com/bengobox/inventory-service/internal/ent/requisitionline"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
)

type reqLine struct {
	item     *ent.Item
	qty      float64
	supplier *uuid.UUID
}

// requisition creates an inventory requisition in the given status.
func (e *gatedEnv) requisition(ref string, status entreq.Status, project *uuid.UUID, lines ...reqLine) *ent.Requisition {
	e.t.Helper()
	ctx := context.Background()
	rq := e.client.Requisition.Create().SetTenantID(e.tenant).SetReferenceNumber(ref).SetStatus(status).
		SetNillableProjectID(project).SaveX(ctx)
	for _, l := range lines {
		e.client.RequisitionLine.Create().SetTenantID(e.tenant).SetRequisitionID(rq.ID).SetItemID(l.item.ID).
			SetQuantity(l.qty).SetEstimatedPrice(100).SetNillableSupplierID(l.supplier).ExecX(ctx)
	}
	return rq
}

func (e *gatedEnv) requisitionStatus(rq *ent.Requisition) entreq.Status {
	e.t.Helper()
	return e.client.Requisition.GetX(context.Background(), rq.ID).Status
}

func (e *gatedEnv) orderLines(rq *ent.Requisition) int {
	e.t.Helper()
	ctx := context.Background()
	ids := e.client.PurchaseOrder.Query().Where(entpo.RequisitionID(rq.ID)).IDsX(ctx)
	return e.client.PurchaseOrderLine.Query().Where(entpoline.PoIDIn(ids...)).CountX(ctx)
}

func TestIssueRequisition_SecondIssueTakesOnlyOpenLines(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	rice, oil := e.item("RICE", 10), e.item("OIL", 1)
	rq := e.requisition("REQ-1", entreq.StatusApproved, nil, reqLine{item: rice, qty: 4}, reqLine{item: oil, qty: 3})
	path := "/inventory/requisitions/" + rq.ID.String() + "/issue"
	body := map[string]any{"warehouse_id": e.wh}

	code, out := e.call(http.MethodPost, path, body)
	if code != http.StatusOK || out["issued"] != float64(1) || out["completed"] != false {
		t.Fatalf("first issue: got %d %v", code, out)
	}
	short := out["lines"].([]any)[1].(map[string]any)
	if msg, _ := short["error"].(string); !strings.Contains(msg, "only 1 available") {
		t.Fatalf("the short line must say what is available, got %v", short)
	}
	if e.onHandAt(rice, e.wh) != 6 || e.onHandAt(oil, e.wh) != 1 {
		t.Fatalf("stock after first issue: rice %v oil %v", e.onHandAt(rice, e.wh), e.onHandAt(oil, e.wh))
	}
	if got := e.requisitionStatus(rq); got != entreq.StatusApproved {
		t.Fatalf("a partly issued requisition stays approved, got %s", got)
	}

	e.client.InventoryBalance.Update().
		Where(inventorybalance.ItemID(oil.ID), inventorybalance.WarehouseID(e.wh)).
		SetOnHand(5).SetAvailable(5).ExecX(ctx)
	code, out = e.call(http.MethodPost, path, body)
	if code != http.StatusOK || out["completed"] != true || out["issued"] != float64(2) {
		t.Fatalf("second issue: got %d %v", code, out)
	}
	if e.onHandAt(rice, e.wh) != 6 || e.onHandAt(oil, e.wh) != 2 {
		t.Fatalf("the rice left stock twice or the oil did not: rice %v oil %v", e.onHandAt(rice, e.wh), e.onHandAt(oil, e.wh))
	}
	if got := e.requisitionStatus(rq); got != entreq.StatusCompleted {
		t.Fatalf("want completed, got %s", got)
	}
	if code, out = e.call(http.MethodPost, path, body); code != http.StatusConflict {
		t.Fatalf("a completed requisition must not be issued again, got %d %v", code, out)
	}
}

func TestIssueRequisition_TwoAtOnceIssueOnce(t *testing.T) {
	e := newGatedEnv(t)
	rice := e.item("RICE", 10)
	rq := e.requisition("REQ-2", entreq.StatusApproved, nil, reqLine{item: rice, qty: 4})

	codes := make([]int, 4)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/issue", map[string]any{"warehouse_id": e.wh})
		}()
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusOK {
			ok++
		} else if c != http.StatusConflict {
			t.Fatalf("want 200 or 409, got %v", codes)
		}
	}
	if ok != 1 || e.onHandAt(rice, e.wh) != 6 {
		t.Fatalf("the goods must leave once: codes %v, on hand %v", codes, e.onHandAt(rice, e.wh))
	}
	if n := e.client.StockAdjustment.Query().Where(stockadjustment.Reference("REQ-2")).CountX(context.Background()); n != 1 {
		t.Fatalf("want 1 adjustment, got %d", n)
	}
}

func TestApproveRequisition_LineWithoutSupplierStaysOpen(t *testing.T) {
	e := newGatedEnv(t)
	rice, oil := e.item("RICE", 0), e.item("OIL", 0)
	rq := e.requisition("REQ-3", entreq.StatusSubmitted, nil,
		reqLine{item: rice, qty: 4, supplier: &e.sup}, reqLine{item: oil, qty: 3})
	base := "/inventory/requisitions/" + rq.ID.String()

	if code, out := e.call(http.MethodPost, base+"/approve", nil); code != http.StatusOK || out["status"] != "approved" {
		t.Fatalf("approve: got %d %v", code, out)
	}
	if n := e.orderLines(rq); n != 1 {
		t.Fatalf("only the line with a supplier is ordered on approval, got %d", n)
	}
	_, got := e.call(http.MethodGet, base, nil)
	lines := got["lines"].([]any)
	first, second := lines[0].(map[string]any), lines[1].(map[string]any)
	if first["fulfilment"] != "ordered" || first["item_name"] != "Item RICE" || second["fulfilment"] != nil {
		t.Fatalf("lines must show what was ordered, got %v", lines)
	}

	order := map[string]any{"supplier_id": e.sup, "warehouse_id": e.wh}
	code, out := e.call(http.MethodPost, base+"/convert-to-po", order)
	if code != http.StatusCreated || out["total_amount"] != float64(300) || out["lines_left"] != float64(0) {
		t.Fatalf("ordering the rest: got %d %v", code, out)
	}
	if n := e.orderLines(rq); n != 2 || e.requisitionStatus(rq) != entreq.StatusOrdered {
		t.Fatalf("want 2 ordered lines and status ordered, got %d %s", n, e.requisitionStatus(rq))
	}
	if code, out = e.call(http.MethodPost, base+"/convert-to-po", order); code != http.StatusConflict {
		t.Fatalf("ordering twice: want 409, got %d %v", code, out)
	}
}

func TestIssueRequisition_LeavesOrderedLinesAlone(t *testing.T) {
	e := newGatedEnv(t)
	rice, oil := e.item("RICE", 0), e.item("OIL", 5)
	rq := e.requisition("REQ-4", entreq.StatusSubmitted, nil,
		reqLine{item: rice, qty: 4, supplier: &e.sup}, reqLine{item: oil, qty: 3})
	base := "/inventory/requisitions/" + rq.ID.String()
	e.call(http.MethodPost, base+"/approve", nil)

	code, out := e.call(http.MethodPost, base+"/issue", map[string]any{"warehouse_id": e.wh})
	if code != http.StatusOK || out["status"] != "ordered" {
		t.Fatalf("one line ordered and one issued: got %d %v", code, out)
	}
	if e.onHandAt(oil, e.wh) != 2 || e.onHandAt(rice, e.wh) != 0 {
		t.Fatalf("stock: oil %v rice %v", e.onHandAt(oil, e.wh), e.onHandAt(rice, e.wh))
	}
}

func TestConvertRequisition_OnlyWhenApprovedAndOnce(t *testing.T) {
	e := newGatedEnv(t)
	rice := e.item("RICE", 0)
	order := map[string]any{"supplier_id": e.sup, "warehouse_id": e.wh}
	for _, st := range []entreq.Status{entreq.StatusDraft, entreq.StatusSubmitted, entreq.StatusRejected, entreq.StatusCompleted} {
		rq := e.requisition("REQ-"+string(st), st, nil, reqLine{item: rice, qty: 1})
		if code, out := e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/convert-to-po", order); code != http.StatusConflict {
			t.Fatalf("%s: want 409, got %d %v", st, code, out)
		}
	}

	rq := e.requisition("REQ-5", entreq.StatusApproved, nil, reqLine{item: rice, qty: 2})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/convert-to-po", order)
		}()
	}
	wg.Wait()
	if n := e.orderLines(rq); n != 1 {
		t.Fatalf("clicking four times must order once, got %d lines", n)
	}
}

func TestConvertRequisition_OrdersLinkedExternalGoods(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	chairs := e.item("CHAIR", 0)
	rq := e.client.Requisition.Create().SetTenantID(e.tenant).SetReferenceNumber("REQ-6").
		SetRequestType(entreq.RequestTypeExternalItem).SetStatus(entreq.StatusApproved).SaveX(ctx)
	e.client.RequisitionLine.Create().SetTenantID(e.tenant).SetRequisitionID(rq.ID).SetItemType(entreqline.ItemTypeExternal).
		SetItemID(chairs.ID).SetQuantity(2).SetEstimatedPrice(50).ExecX(ctx)
	e.client.RequisitionLine.Create().SetTenantID(e.tenant).SetRequisitionID(rq.ID).SetItemType(entreqline.ItemTypeExternal).
		SetDescription("A sign, no catalogue item").SetQuantity(1).ExecX(ctx)

	code, out := e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/convert-to-po",
		map[string]any{"supplier_id": e.sup, "warehouse_id": e.wh})
	if code != http.StatusCreated || out["total_amount"] != float64(100) || out["lines_left"] != float64(1) {
		t.Fatalf("got %d %v", code, out)
	}
	if got := e.requisitionStatus(rq); got != entreq.StatusApproved {
		t.Fatalf("a line is still open, so it stays approved, got %s", got)
	}
}

func TestApproveRequisition_OnlyFromSubmitted(t *testing.T) {
	e := newGatedEnv(t)
	rice := e.item("RICE", 0)
	for _, st := range []entreq.Status{entreq.StatusOrdered, entreq.StatusCompleted, entreq.StatusRejected} {
		rq := e.requisition("REQ-"+string(st), st, nil, reqLine{item: rice, qty: 1, supplier: &e.sup})
		if code, out := e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/approve", nil); code != http.StatusConflict {
			t.Fatalf("%s: want 409, got %d %v", st, code, out)
		}
		if e.requisitionStatus(rq) != st || e.orderLines(rq) != 0 {
			t.Fatalf("%s requisition changed", st)
		}
	}
}

func TestApproveRequisition_OrderGoesToTheBranchNamed(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	rice, outlet := e.item("RICE", 0), uuid.New()
	e.client.Warehouse.UpdateOneID(e.wh2).SetOutletID(outlet).ExecX(ctx)
	// The branch is stored as the outlet's id, or as the warehouse's own id when it has no outlet.
	for ref, branch := range map[string]uuid.UUID{"REQ-OUTLET": outlet, "REQ-WAREHOUSE": e.wh2} {
		rq := e.requisition(ref, entreq.StatusSubmitted, nil, reqLine{item: rice, qty: 1, supplier: &e.sup})
		e.client.Requisition.UpdateOneID(rq.ID).SetOutletID(branch).ExecX(ctx)
		e.call(http.MethodPost, "/inventory/requisitions/"+rq.ID.String()+"/approve", nil)
		po := e.client.PurchaseOrder.Query().Where(entpo.RequisitionID(rq.ID)).OnlyX(ctx)
		if po.WarehouseID == nil || *po.WarehouseID != e.wh2 {
			t.Fatalf("%s: the order must be delivered to the branch, got %v", ref, po.WarehouseID)
		}
	}
}

func TestApproveRequisition_ProjectGoodsInStockAreNotOrdered(t *testing.T) {
	e := newGatedEnv(t)
	project := uuid.New()
	inStock, short := e.item("PIPE", 10), e.item("VALVE", 1)

	covered := e.requisition("REQ-7", entreq.StatusSubmitted, &project, reqLine{item: inStock, qty: 4, supplier: &e.sup})
	e.call(http.MethodPost, "/inventory/requisitions/"+covered.ID.String()+"/approve", nil)
	if e.orderLines(covered) != 0 || e.requisitionStatus(covered) != entreq.StatusApproved {
		t.Fatalf("goods on the shelf wait to be issued: %d lines ordered, %s", e.orderLines(covered), e.requisitionStatus(covered))
	}
	code, out := e.call(http.MethodPost, "/inventory/requisitions/"+covered.ID.String()+"/issue", map[string]any{"warehouse_id": e.wh})
	if code != http.StatusOK || out["status"] != "completed" {
		t.Fatalf("issue to the project: got %d %v", code, out)
	}
	if n := e.client.StockAdjustment.Query().
		Where(stockadjustment.Reference("REQ-7"), stockadjustment.ReasonEQ(stockadjustment.ReasonProjectIssue)).
		CountX(context.Background()); n != 1 {
		t.Fatalf("want 1 project issue, got %d", n)
	}

	missing := e.requisition("REQ-8", entreq.StatusSubmitted, &project, reqLine{item: short, qty: 4, supplier: &e.sup})
	e.call(http.MethodPost, "/inventory/requisitions/"+missing.ID.String()+"/approve", nil)
	if e.orderLines(missing) != 1 || e.requisitionStatus(missing) != entreq.StatusOrdered {
		t.Fatalf("short goods are ordered: %d lines, %s", e.orderLines(missing), e.requisitionStatus(missing))
	}
}

func TestCreateRequisition_PricesLinesAndKeepsAllOrNothing(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	rice := e.item("RICE", 0) // costs 100
	line := func(id uuid.UUID, qty float64) map[string]any {
		return map[string]any{"item_type": "inventory", "item_id": id, "quantity": qty}
	}
	create := func(lines ...map[string]any) (int, map[string]any) {
		return e.call(http.MethodPost, "/inventory/requisitions", map[string]any{
			"request_type": "inventory", "purpose": "Restock", "priority": "medium", "lines": lines,
		})
	}

	code, out := create(line(rice.ID, 3))
	if code != http.StatusCreated {
		t.Fatalf("create: got %d %v", code, out)
	}
	if got := out["lines"].([]any)[0].(map[string]any)["estimated_price"]; got != float64(100) {
		t.Fatalf("a line without a price takes the item's cost, got %v", got)
	}

	if code, out = create(line(rice.ID, 3), line(uuid.New(), 1)); code != http.StatusBadRequest {
		t.Fatalf("unknown item: want 400, got %d %v", code, out)
	}
	if code, out = create(line(rice.ID, 0)); code != http.StatusBadRequest {
		t.Fatalf("zero quantity: want 400, got %d %v", code, out)
	}
	if n := e.client.Requisition.Query().Where(entreq.TenantID(e.tenant)).CountX(ctx); n != 1 {
		t.Fatalf("a refused request must not be saved, got %d requisitions", n)
	}
}

func TestMatchRequisitionLines(t *testing.T) {
	item := uuid.New()
	line := func(qty float64) *ent.RequisitionLine {
		return &ent.RequisitionLine{ID: uuid.New(), ItemID: &item, Quantity: qty}
	}
	a, b, c := line(5), line(3), line(3)

	// The same item three times: one line of 3 was issued, and the line of 5 was ordered with
	// the quantity changed to 6 by the buyer.
	done := matchRequisitionLines([]*ent.RequisitionLine{a, b, c}, linePool{item: {3}}, linePool{item: {6}})
	if done[b.ID] != lineIssued || done[a.ID] != lineOrdered || done[c.ID] != lineOpen {
		t.Fatalf("got a=%q b=%q c=%q", done[a.ID], done[b.ID], done[c.ID])
	}
	if _, finished := fulfilledStatus([]*ent.RequisitionLine{a, b, c}, done); finished {
		t.Fatal("a line is still open")
	}
	if st, _ := fulfilledStatus([]*ent.RequisitionLine{a, b}, done); st != entreq.StatusOrdered {
		t.Fatalf("one ordered line makes it ordered, got %s", st)
	}
	if st, _ := fulfilledStatus([]*ent.RequisitionLine{b}, done); st != entreq.StatusCompleted {
		t.Fatalf("all issued makes it completed, got %s", st)
	}

	approved := 2.0
	d := line(5)
	d.ApprovedQuantity = &approved
	if got := matchRequisitionLines([]*ent.RequisitionLine{d}, linePool{item: {2}}, linePool{}); got[d.ID] != lineIssued {
		t.Fatal("the approver's quantity is the one that is issued")
	}
}
