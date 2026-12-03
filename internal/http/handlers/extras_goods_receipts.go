package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	vat "github.com/Bengo-Hub/httpware/tax"
	"github.com/Bengo-Hub/pagination"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	events "github.com/Bengo-Hub/shared-events"
	"github.com/bengobox/inventory-service/internal/audit"
	"github.com/bengobox/inventory-service/internal/ent"
	entgr "github.com/bengobox/inventory-service/internal/ent/goodsreceipt"
	entgrl "github.com/bengobox/inventory-service/internal/ent/goodsreceiptline"
	entib "github.com/bengobox/inventory-service/internal/ent/inventorybalance"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	entpoline "github.com/bengobox/inventory-service/internal/ent/purchaseorderline"
	entwarehouse "github.com/bengobox/inventory-service/internal/ent/warehouse"
	invmiddleware "github.com/bengobox/inventory-service/internal/http/middleware"
	"github.com/bengobox/inventory-service/internal/modules/documents"
	"github.com/bengobox/inventory-service/internal/modules/stock"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

// actorFromContext resolves the acting user from the request's auth claims for audit entries
// written from a plain context.Context (no *http.Request in scope), falling back to uuid.Nil
// for S2S/system-initiated calls.
func actorFromContext(ctx context.Context) uuid.UUID {
	if claims, ok := authclient.ClaimsFromContext(ctx); ok {
		if id, err := claims.UserID(); err == nil {
			return id
		}
	}
	return uuid.Nil
}

// ─── Goods Receipt Notes (GRN) + 3-way match (procurement) ──────────────────
// A GRN records the physical receipt of goods against a PO. Posting a GRN moves
// accepted stock in, advances PO line quantity_received + PO status, and (on full
// receipt) emits the enriched purchase_order.received event treasury consumes for
// supplier auto-payout. 3-way match compares ordered ↔ received ↔ invoiced.

type grnLinePayload struct {
	PurchaseOrderLineID *uuid.UUID `json:"purchase_order_line_id"`
	ItemID              uuid.UUID  `json:"item_id"`
	QuantityReceived    float64    `json:"quantity_received"`
	QuantityAccepted    float64    `json:"quantity_accepted"`
	QuantityRejected    float64    `json:"quantity_rejected"`
	UnitCost            float64    `json:"unit_cost"`
	RejectionReason     string     `json:"rejection_reason"`
	// Serials are captured for serial-tracked items: one serial per accepted unit. Each becomes
	// an InventorySerial row (status=available) when the GRN is posted.
	Serials []string `json:"serials,omitempty"`
	// Lot/batch capture for lot-tracked items: a lot number + optional expiry. Becomes an
	// InventoryLot layer (for FIFO/FEFO costing) when the GRN is posted.
	LotNumber  string     `json:"lot_number,omitempty"`
	ExpiryDate *time.Time `json:"expiry_date,omitempty"`
	// NewSellingPrice + PriceScope let the merchant adjust the customer-facing price for this
	// item alongside the receipt's cost. Applied at post time (see postGoodsReceiptCore):
	// "all_stock" (default) applies immediately and everywhere; "new_stock_only" queues it via
	// PendingPriceChange so stock already on hand keeps selling at its current price until it's
	// sold through.
	NewSellingPrice *float64 `json:"new_selling_price,omitempty"`
	PriceScope      string   `json:"price_scope,omitempty"`
	// CloseRemaining settles the rest of this order line as never coming: when the receipt
	// posts, whatever is still outstanding after it (all of it when nothing arrived) is closed
	// on the PO line, so the order can finish as received instead of staying partially received.
	CloseRemaining bool `json:"close_remaining,omitempty"`
}

type grnPayload struct {
	WarehouseID *uuid.UUID `json:"warehouse_id"`
	ReceivedBy  *uuid.UUID `json:"received_by"`
	// ReceivedDate is the day the goods actually arrived ("YYYY-MM-DD", optional). Blank or today
	// means now; an earlier day back-dates the receipt (stock.ResolveReceivedDate) so stock history,
	// the lot and the vendor bill sit on that day while created_at keeps the entry time.
	ReceivedDate string           `json:"received_date"`
	Notes        string           `json:"notes"`
	Lines        []grnLinePayload `json:"lines"`
	// Same as on a purchase order: accepts the price guard's warnings, with a reason.
	ConfirmPriceDeviation bool   `json:"confirm_price_deviation,omitempty"`
	PriceDeviationReason  string `json:"price_deviation_reason,omitempty"`
	// Settlement records that the supplier was paid on receipt (Settle now); only accepted while
	// the tenant setting receipt_settlement.auto_settle_on_receipt is on. See extras_grn_settlement.go.
	Settlement *grnSettlementInput `json:"settlement,omitempty"`
}

// grnLinesForGuard checks only lines that carry their own price; a line without one is billed
// at the (already checked) PO line price. Priced in the PO line's unit.
func grnLinesForGuard(lines []grnLinePayload, poLines []*ent.PurchaseOrderLine) []priceGuardLine {
	unitByPOLine := make(map[uuid.UUID]*uuid.UUID, len(poLines))
	for _, pl := range poLines {
		unitByPOLine[pl.ID] = pl.UnitID
	}
	out := make([]priceGuardLine, 0, len(lines))
	for _, l := range lines {
		qty := l.QuantityAccepted
		if qty <= 0 {
			qty = l.QuantityReceived
		}
		if l.UnitCost == 0 || qty <= 0 {
			continue
		}
		g := priceGuardLine{ItemID: l.ItemID, Quantity: qty, UnitCost: l.UnitCost}
		if l.PurchaseOrderLineID != nil {
			g.UnitID = unitByPOLine[*l.PurchaseOrderLineID]
		}
		out = append(out, g)
	}
	return out
}

type grnLineDTO struct {
	ID                  uuid.UUID  `json:"id"`
	PurchaseOrderLineID *uuid.UUID `json:"purchase_order_line_id"`
	ItemID              uuid.UUID  `json:"item_id"`
	// Human identifiers so the UI never has to render raw item UUIDs in the receipt drawer.
	ItemName         string   `json:"item_name,omitempty"`
	Sku              string   `json:"sku,omitempty"`
	Barcode          string   `json:"barcode,omitempty"`
	QuantityReceived float64  `json:"quantity_received"`
	QuantityAccepted float64  `json:"quantity_accepted"`
	QuantityRejected float64  `json:"quantity_rejected"`
	UnitCost         float64  `json:"unit_cost"`
	RejectionReason  string   `json:"rejection_reason"`
	Serials          []string `json:"serials,omitempty"`
	LotNumber        string   `json:"lot_number,omitempty"`
	NewSellingPrice  *float64 `json:"new_selling_price,omitempty"`
	PriceScope       string   `json:"price_scope,omitempty"`
	CloseRemaining   bool     `json:"close_remaining,omitempty"`
}

type grnDTO struct {
	ID              uuid.UUID  `json:"id"`
	GrnNumber       string     `json:"grn_number"`
	PurchaseOrderID uuid.UUID  `json:"purchase_order_id"`
	SupplierID      *uuid.UUID `json:"supplier_id"`
	WarehouseID     *uuid.UUID `json:"warehouse_id"`
	// WarehouseName is the receiving outlet/warehouse's human name — enriched by the API so
	// list/detail views never have to render (or re-fetch) a raw warehouse UUID.
	WarehouseName string     `json:"warehouse_name,omitempty"`
	Status        string     `json:"status"`
	Notes         string     `json:"notes"`
	ReceivedDate  time.Time  `json:"received_date"`
	ReceivedBy    *uuid.UUID `json:"received_by,omitempty"`
	// ReceivedByName is ReceivedBy resolved to a display name — who actually received this
	// stock, surfaced so admins/managers can audit purchases the same way as adjustments.
	ReceivedByName string       `json:"received_by_name,omitempty"`
	Lines          []grnLineDTO `json:"lines,omitempty"`
	// Settlement is the payment recorded on receipt (Settle now), if any.
	Settlement *grnSettlementInput `json:"settlement,omitempty"`
}

func grnToDTO(g *ent.GoodsReceipt, lines []*ent.GoodsReceiptLine) grnDTO {
	dto := grnDTO{
		ID: g.ID, GrnNumber: g.GrnNumber, PurchaseOrderID: g.PurchaseOrderID,
		SupplierID: g.SupplierID, WarehouseID: g.WarehouseID, Status: string(g.Status),
		Notes: g.Notes, ReceivedDate: g.ReceivedDate, ReceivedBy: g.ReceivedBy,
		Settlement: grnSettlementFromMetadata(g.Metadata),
	}
	for _, l := range lines {
		dto.Lines = append(dto.Lines, grnLineDTO{
			ID: l.ID, PurchaseOrderLineID: l.PurchaseOrderLineID, ItemID: l.ItemID,
			QuantityReceived: l.QuantityReceived, QuantityAccepted: l.QuantityAccepted,
			QuantityRejected: l.QuantityRejected, UnitCost: l.UnitCost, RejectionReason: l.RejectionReason,
			Serials: l.Serials, LotNumber: l.LotNumber,
			NewSellingPrice: l.NewSellingPrice, PriceScope: l.PriceScope,
			CloseRemaining: l.CloseRemaining,
		})
	}
	return dto
}

// warehouseNamesByID batch-resolves warehouse names for a set of ids — the same "enrich once,
// per page/response, never N+1" shape as the item name/SKU lookups elsewhere in this file.
// Missing/zero ids are simply absent from the returned map.
func (h *InventoryExtrasHandler) warehouseNamesByID(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) map[uuid.UUID]string {
	names := make(map[uuid.UUID]string, len(ids))
	if len(ids) == 0 {
		return names
	}
	warehouses, err := h.orm.Warehouse.Query().
		Where(entwarehouse.TenantID(tenantID), entwarehouse.IDIn(ids...)).
		Select(entwarehouse.FieldID, entwarehouse.FieldName).
		All(ctx)
	if err != nil {
		return names
	}
	for _, wh := range warehouses {
		names[wh.ID] = wh.Name
	}
	return names
}

// grnToDTOWithItems is grnToDTO plus item name/SKU/barcode + warehouse name enrichment for
// line-bearing responses — the receipt drawer must show human identifiers, never raw UUIDs. The
// posted-event path already fetched item names/SKUs but the API DTO never carried them.
func (h *InventoryExtrasHandler) grnToDTOWithItems(ctx context.Context, tenantID uuid.UUID, g *ent.GoodsReceipt, lines []*ent.GoodsReceiptLine) grnDTO {
	dto := grnToDTO(g, lines)
	if g.WarehouseID != nil {
		if names := h.warehouseNamesByID(ctx, tenantID, []uuid.UUID{*g.WarehouseID}); names[*g.WarehouseID] != "" {
			dto.WarehouseName = names[*g.WarehouseID]
		}
	}
	if len(lines) == 0 {
		return dto
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		ids = append(ids, l.ItemID)
	}
	items, err := h.orm.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.IDIn(ids...)).
		Select(entitem.FieldID, entitem.FieldName, entitem.FieldSku, entitem.FieldBarcode).
		All(ctx)
	if err != nil {
		return dto
	}
	type ident struct{ name, sku, barcode string }
	byID := make(map[uuid.UUID]ident, len(items))
	for _, it := range items {
		byID[it.ID] = ident{name: it.Name, sku: it.Sku, barcode: it.Barcode}
	}
	for i := range dto.Lines {
		if id, ok := byID[dto.Lines[i].ItemID]; ok {
			dto.Lines[i].ItemName = id.name
			dto.Lines[i].Sku = id.sku
			dto.Lines[i].Barcode = id.barcode
		}
	}
	return dto
}

func (h *InventoryExtrasHandler) registerGoodsReceiptRoutes(r chi.Router, perm func(string) func(http.Handler) http.Handler, add, change string) {
	r.Get("/inventory/goods-receipts", h.ListGoodsReceipts)
	r.Get("/inventory/goods-receipts/{grnID}", h.GetGoodsReceipt)
	r.Get("/inventory/goods-receipts/{grnID}/pdf", h.GenerateGoodsReceiptPDF)
	// Pay on receipt: the supplier bill treasury raised for the receipt (with settle_error), and
	// the treasury accounts a supplier can be paid from.
	r.Get("/inventory/goods-receipts/{grnID}/bill", h.GetGoodsReceiptBill)
	r.Get("/inventory/settlement-accounts", h.ListSettlementAccounts)
	r.With(perm(add)).Post("/inventory/purchase-orders/{poID}/goods-receipts", h.CreateGoodsReceipt)
	// Idempotency-Key guarded: a retried post (flaky connection, terminal replay) must not
	// double-create cost layers or double-advance the PO.
	r.With(perm(change), invmiddleware.Idempotency(h.orm)).Post("/inventory/goods-receipts/{grnID}/post", h.PostGoodsReceipt)
	// Cancel a draft receipt (a duplicate, or one that will not be posted). Posted receipts are
	// reversed with a purchase return instead.
	r.With(perm(change)).Post("/inventory/goods-receipts/{grnID}/cancel", h.CancelGoodsReceipt)
	r.Get("/inventory/purchase-orders/{poID}/match", h.MatchPurchaseOrder)
}

// dedupeNonEmpty trims, drops empties, and removes duplicate serial strings (case-sensitive),
// preserving order. Keeps serial capture clean before persistence.
func dedupeNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// convertGRNLineToStockUnit rewrites a goods-receipt line's accepted/received quantities and unit
// cost (in memory, for this posting) from its purchase-order line's unit into the item's stock
// unit. Same unit, no PO line or no unit: unchanged. A unit that can't be converted (a "box"
// with no content bridge) is left as entered and logged, so receiving is never blocked.
func (h *InventoryExtrasHandler) convertGRNLineToStockUnit(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, l *ent.GoodsReceiptLine) {
	if l.PurchaseOrderLineID == nil || l.QuantityAccepted == 0 {
		return
	}
	pol, err := tx.PurchaseOrderLine.Get(ctx, *l.PurchaseOrderLineID)
	if err != nil || pol.UnitID == nil {
		return
	}
	itm, err := tx.Item.Query().Where(entitem.TenantID(tenantID), entitem.ID(l.ItemID)).WithUnits().Only(ctx)
	if err != nil || itm.UnitID == nil || *itm.UnitID == *pol.UnitID || itm.Edges.Units == nil {
		return
	}
	entry, err := tx.Unit.Get(ctx, *pol.UnitID)
	if err != nil {
		return
	}
	converted, ok := stock.ConvertToStockUnit(itm, l.QuantityAccepted, entry.Abbreviation)
	if !ok || converted <= 0 {
		h.log.Warn("goods receipt: line unit not convertible to stock unit; received as entered",
			zap.String("sku", itm.Sku), zap.String("line_unit", entry.Abbreviation),
			zap.String("stock_unit", itm.Edges.Units.Abbreviation))
		return
	}
	factor := converted / l.QuantityAccepted // stock units per entered unit
	l.QuantityAccepted = converted
	l.QuantityReceived *= factor
	l.QuantityRejected *= factor
	if l.UnitCost > 0 {
		l.UnitCost /= factor
	}
}

// applyStockIn upserts a warehouse-scoped InventoryBalance, incrementing on_hand
// + available by qty (shared receipt logic).
func (h *InventoryExtrasHandler) applyStockIn(ctx context.Context, tx *ent.Tx, tenantID, warehouseID, itemID uuid.UUID, qty float64) error {
	if qty <= 0 {
		return nil
	}
	bal, err := tx.InventoryBalance.Query().
		Where(entib.TenantID(tenantID), entib.ItemID(itemID), entib.WarehouseID(warehouseID)).
		First(ctx)
	var before float64
	if ent.IsNotFound(err) {
		before = 0
		if _, e := tx.InventoryBalance.Create().
			SetTenantID(tenantID).SetItemID(itemID).SetWarehouseID(warehouseID).
			SetOnHand(qty).SetAvailable(qty).SetReserved(0).Save(ctx); e != nil {
			return e
		}
	} else if err != nil {
		return err
	} else {
		before = bal.OnHand
		if _, e := tx.InventoryBalance.UpdateOneID(bal.ID).
			SetOnHand(bal.OnHand + qty).SetAvailable(bal.Available + qty).Save(ctx); e != nil {
			return e
		}
	}
	// Fire stock.updated + low-stock recheck + recipe re-enable cascade. Goods-receipt stock-in
	// previously wrote the balance directly and skipped this, so received stock never re-enabled
	// sold-out recipes or cleared low-stock alerts.
	if h.stockSvc != nil {
		h.stockSvc.EmitStockInCascade(ctx, tx, tenantID, itemID, warehouseID, before, before+qty)
	}
	return nil
}

// ListGoodsReceipts handles GET /inventory/goods-receipts.
//
//	@Summary  List goods receipts
//	@Tags     Procurement
//	@Produce  json
//	@Param    purchase_order_id  query  string  false  "Filter by PO"
//	@Param    status             query  string  false  "Filter by status"
//	@Success  200  {object}  map[string]interface{}
//	@Security bearerAuth
//	@Router   /{tenant}/inventory/goods-receipts [get]
func (h *InventoryExtrasHandler) ListGoodsReceipts(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	p := pagination.Parse(r)
	q := h.orm.GoodsReceipt.Query().Where(entgr.TenantID(tenantID))
	if s := r.URL.Query().Get("status"); s != "" {
		q = q.Where(entgr.StatusEQ(entgr.Status(s)))
	}
	if po := r.URL.Query().Get("purchase_order_id"); po != "" {
		if id, e := uuid.Parse(po); e == nil {
			q = q.Where(entgr.PurchaseOrderID(id))
		}
	}
	if from, to, ok := parseCreatedAtRange(r); ok {
		q = q.Where(entgr.ReceivedDateGTE(from), entgr.ReceivedDateLTE(to))
	}
	total, _ := q.Clone().Count(r.Context())
	rows, err := q.Order(ent.Desc(entgr.FieldReceivedDate)).Limit(p.Limit).Offset(p.Offset).All(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to list goods receipts")
		return
	}
	warehouseIDs := make([]uuid.UUID, 0, len(rows))
	receivedByIDs := make([]uuid.UUID, 0, len(rows))
	for _, g := range rows {
		if g.WarehouseID != nil {
			warehouseIDs = append(warehouseIDs, *g.WarehouseID)
		}
		if g.ReceivedBy != nil {
			receivedByIDs = append(receivedByIDs, *g.ReceivedBy)
		}
	}
	warehouseNames := h.warehouseNamesByID(r.Context(), tenantID, warehouseIDs)
	receivedByNames := actorNamesByID(r.Context(), h.orm, tenantID, receivedByIDs)
	out := make([]grnDTO, len(rows))
	for i, g := range rows {
		out[i] = grnToDTO(g, nil)
		if g.WarehouseID != nil {
			out[i].WarehouseName = warehouseNames[*g.WarehouseID]
		}
		if g.ReceivedBy != nil {
			out[i].ReceivedByName = receivedByNames[*g.ReceivedBy]
		}
	}
	writeJSON(w, http.StatusOK, pagination.NewResponse(out, total, p))
}

// GetGoodsReceipt handles GET /inventory/goods-receipts/{grnID}.
//
//	@Summary  Get a goods receipt with its lines
//	@Tags     Procurement
//	@Produce  json
//	@Param    grnID  path  string  true  "GRN ID"
//	@Success  200  {object}  grnDTO
//	@Security bearerAuth
//	@Router   /{tenant}/inventory/goods-receipts/{grnID} [get]
func (h *InventoryExtrasHandler) GetGoodsReceipt(w http.ResponseWriter, r *http.Request) {
	tenantID, g, ok := h.loadGRN(w, r)
	if !ok {
		return
	}
	lines, _ := h.orm.GoodsReceiptLine.Query().Where(entgrl.GoodsReceiptID(g.ID), entgrl.TenantID(tenantID)).All(r.Context())
	writeJSON(w, http.StatusOK, h.grnToDTOWithItems(r.Context(), tenantID, g, lines))
}

// CreateGoodsReceipt handles POST /inventory/purchase-orders/{poID}/goods-receipts.
//
//	@Summary  Create a draft goods receipt against a purchase order
//	@Tags     Procurement
//	@Accept   json
//	@Produce  json
//	@Param    poID  path  string  true  "Purchase order ID"
//	@Param    body  body  grnPayload  true  "GRN payload"
//	@Success  201  {object}  grnDTO
//	@Security bearerAuth
//	@Router   /{tenant}/inventory/purchase-orders/{poID}/goods-receipts [post]
func (h *InventoryExtrasHandler) CreateGoodsReceipt(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	poID, err := uuid.Parse(chi.URLParam(r, "poID"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "Invalid purchase order ID")
		return
	}
	po, err := h.orm.PurchaseOrder.Query().Where(entpo.ID(poID), entpo.TenantID(tenantID)).Only(r.Context())
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Purchase order not found")
		return
	}
	if !poAcceptsReceipts(po.Status.String()) {
		writeError(w, http.StatusConflict, "ORDER_CLOSED", "This purchase order is already fully received or cancelled")
		return
	}
	// One open receipt per order: post or cancel the existing draft before recording another,
	// otherwise the same delivery ends up recorded (and later stocked) twice.
	if live, lerr := h.liveOpenGoodsReceipts(r.Context(), tenantID, poID); lerr == nil && len(live) > 0 {
		writeError(w, http.StatusConflict, "RECEIPT_OPEN",
			"Goods receipt "+live[0].GrnNumber+" is still open for this order (draft or awaiting approval). Post or cancel it before recording another.")
		return
	}
	var req grnPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "At least one received line is required")
		return
	}
	receivedDate, derr := stock.ResolveReceivedDate(req.ReceivedDate, time.Now())
	if derr != nil {
		writeError(w, http.StatusBadRequest, "INVALID_RECEIVED_DATE", derr.Error())
		return
	}
	poLines, _ := h.orm.PurchaseOrderLine.Query().Where(entpoline.PoID(poID)).All(r.Context())
	if code, msg := validateReceiptClosures(req.Lines, poLines); code != "" {
		writeError(w, http.StatusUnprocessableEntity, code, msg)
		return
	}
	if req.Settlement != nil && !receiptAutoSettleAllowed(r) {
		// The plan has no pay-on-receipt: the receipt still posts, only the payment is not recorded.
		h.log.Warn("goods receipt settlement dropped: plan lacks receipt_auto_settle", zap.String("tenant_id", tenantID.String()))
		req.Settlement = nil
	}
	if req.Settlement != nil {
		setting := tenantconfig.ReceiptSettlementFor(tenantconfig.Get(r.Context(), h.orm, tenantID))
		if code, msg := validateGRNSettlement(req.Settlement, setting, req.Lines); code != "" {
			writeError(w, http.StatusUnprocessableEntity, code, msg)
			return
		}
	}
	if gl := grnLinesForGuard(req.Lines, poLines); len(gl) > 0 {
		guard, gerr := h.checkPurchasePrices(r.Context(), tenantID, gl)
		if gerr != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to check receipt prices")
			return
		}
		if writePriceGuard(w, guard, req.ConfirmPriceDeviation, req.PriceDeviationReason) {
			return
		}
		req.Notes = appendNote(req.Notes, priceGuardNote(guard, req.PriceDeviationReason))
	}
	grnNumber := "GRN-" + strings.ToUpper(uuid.New().String()[:8])
	if h.docSvc != nil {
		if n, derr := h.docSvc.Seq().GenerateNumber(r.Context(), tenantID, documents.DocTypeGRN); derr == nil && n != "" {
			grnNumber = n
		}
	}
	warehouseID := po.WarehouseID
	if req.WarehouseID != nil {
		warehouseID = req.WarehouseID
	}
	create := h.orm.GoodsReceipt.Create().
		SetTenantID(tenantID).SetGrnNumber(grnNumber).SetPurchaseOrderID(poID).
		SetNillableSupplierID(po.SupplierID).SetNillableWarehouseID(warehouseID).SetNotes(req.Notes).
		SetReceivedDate(receivedDate)
	if req.ReceivedBy != nil {
		create = create.SetReceivedBy(*req.ReceivedBy)
	}
	if req.Settlement != nil {
		create = create.SetMetadata(map[string]any{grnSettlementMetaKey: req.Settlement.metadata()})
	}
	g, err := create.Save(r.Context())
	if err != nil {
		h.log.Error("create GRN failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "CREATE_FAILED", "Failed to create goods receipt")
		return
	}
	// Which of the received items are serial-tracked (require one serial per accepted unit).
	lineItemIDs := make([]uuid.UUID, 0, len(req.Lines))
	for _, l := range req.Lines {
		lineItemIDs = append(lineItemIDs, l.ItemID)
	}
	serialTracked := map[uuid.UUID]bool{}
	if items, e := h.orm.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.IDIn(lineItemIDs...), entitem.TrackSerialNumbers(true)).
		Select(entitem.FieldID).All(r.Context()); e == nil {
		for _, it := range items {
			serialTracked[it.ID] = true
		}
	}
	for _, l := range req.Lines {
		accepted := l.QuantityAccepted
		if accepted == 0 && l.QuantityRejected == 0 {
			accepted = l.QuantityReceived // default: all received are accepted
		}
		// Serial-tracked items must carry exactly one serial per accepted unit.
		serials := dedupeNonEmpty(l.Serials)
		if serialTracked[l.ItemID] && float64(len(serials)) != accepted {
			_, _ = h.orm.GoodsReceipt.Delete().Where(entgr.ID(g.ID)).Exec(r.Context())
			writeError(w, http.StatusUnprocessableEntity, "SERIAL_COUNT_MISMATCH",
				"serial-tracked item requires one unique serial per accepted unit")
			return
		}
		lc := h.orm.GoodsReceiptLine.Create().
			SetTenantID(tenantID).SetGoodsReceiptID(g.ID).SetItemID(l.ItemID).
			SetQuantityReceived(l.QuantityReceived).SetQuantityAccepted(accepted).
			SetQuantityRejected(l.QuantityRejected).SetUnitCost(l.UnitCost).SetRejectionReason(l.RejectionReason).
			SetSerials(serials).SetLotNumber(strings.TrimSpace(l.LotNumber)).SetNillableExpiryDate(l.ExpiryDate).
			SetCloseRemaining(l.CloseRemaining)
		if l.NewSellingPrice != nil && *l.NewSellingPrice > 0 {
			lc = lc.SetNewSellingPrice(*l.NewSellingPrice)
		}
		if scope := strings.TrimSpace(l.PriceScope); scope != "" {
			lc = lc.SetPriceScope(scope)
		}
		if l.PurchaseOrderLineID != nil {
			lc = lc.SetPurchaseOrderLineID(*l.PurchaseOrderLineID)
		}
		if _, err := lc.Save(r.Context()); err != nil {
			h.log.Warn("create GRN line failed", zap.Error(err))
		}
	}
	h.publishOutbox(r.Context(), tenantID, "inventory", g.ID, "goods_receipt.created", map[string]any{
		"id": g.ID, "grn_number": g.GrnNumber, "purchase_order_id": poID,
	})
	lines, _ := h.orm.GoodsReceiptLine.Query().Where(entgrl.GoodsReceiptID(g.ID)).All(r.Context())
	writeJSON(w, http.StatusCreated, h.grnToDTOWithItems(r.Context(), tenantID, g, lines))
}

// PostGoodsReceipt handles POST /inventory/goods-receipts/{grnID}/post.
//
//	@Summary  Post a goods receipt — stock-in accepted qty + advance the PO
//	@Tags     Procurement
//	@Produce  json
//	@Param    grnID  path  string  true  "GRN ID"
//	@Success  200  {object}  grnDTO
//	@Security bearerAuth
//	@Router   /{tenant}/inventory/goods-receipts/{grnID}/post [post]
func (h *InventoryExtrasHandler) PostGoodsReceipt(w http.ResponseWriter, r *http.Request) {
	tenantID, g, ok := h.loadGRN(w, r)
	if !ok {
		return
	}
	if g.Status != entgr.StatusDraft {
		writeError(w, http.StatusBadRequest, "INVALID_STATE", "Only draft goods receipts can be posted")
		return
	}
	po, err := h.orm.PurchaseOrder.Query().Where(entpo.ID(g.PurchaseOrderID), entpo.TenantID(tenantID)).WithSupplier().Only(r.Context())
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Purchase order not found")
		return
	}
	if !poAcceptsReceipts(po.Status.String()) {
		writeError(w, http.StatusConflict, "ORDER_CLOSED", "This purchase order is already fully received or cancelled. Cancel this receipt instead of posting it.")
		return
	}
	if !h.gateApproval(w, r, tenantID, "goods_receipt", g.ID, g.GrnNumber, po.TotalAmount) {
		return
	}
	if err := h.postGoodsReceiptOnce(r.Context(), tenantID, g, po); err != nil {
		h.log.Error("post goods receipt failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to post goods receipt")
		return
	}

	lines, _ := h.orm.GoodsReceiptLine.Query().Where(entgrl.GoodsReceiptID(g.ID)).All(r.Context())
	writeJSON(w, http.StatusOK, h.grnToDTOWithItems(r.Context(), tenantID, g, lines))
}

// postGoodsReceiptCore posts an already-created DRAFT goods receipt: stock-in each accepted
// line (applyStockIn — same low-stock/recipe-reenable cascade as any other stock-in), create
// FIFO/FEFO lot layers + register serials, advance the originating PO's line
// quantity_received, recompute the PO's status (partially_received vs received), accrue
// supplier rebate, and publish goods_receipt.posted (+ purchase_order.received on full
// receipt) — the events treasury consumes to post the vendor bill / run auto-payout. Shared
// by the manual multi-line GRN-post endpoint above and ReceivePurchaseOrder's auto-generated
// "receive everything now" GRN, so BOTH paths record a real goods receipt and post to the
// ledger identically — no divergent, ad-hoc stock-bump-only path.
// resolveReceiptWarehouse picks a warehouse for a GRN that specified none: the operating outlet's
// own warehouse (from the X-Outlet-ID context) first, then the tenant default. Mirrors the stock
// service's outlet-aware resolution so receipts surface on the receiving outlet's POS terminal.
// Returns uuid.Nil when nothing resolves.
func (h *InventoryExtrasHandler) resolveReceiptWarehouse(ctx context.Context, tenantID uuid.UUID) uuid.UUID {
	if outletStr := invmiddleware.GetOutletID(ctx); outletStr != "" {
		if oid, perr := uuid.Parse(outletStr); perr == nil {
			if wh, e := h.orm.Warehouse.Query().
				Where(entwarehouse.TenantID(tenantID), entwarehouse.OutletIDEQ(oid), entwarehouse.IsActive(true)).
				First(ctx); e == nil {
				return wh.ID
			}
		}
	}
	if wh, e := h.orm.Warehouse.Query().
		Where(entwarehouse.TenantID(tenantID), entwarehouse.IsDefault(true), entwarehouse.IsActive(true)).
		First(ctx); e == nil {
		return wh.ID
	}
	return uuid.Nil
}

func (h *InventoryExtrasHandler) postGoodsReceiptCore(ctx context.Context, tenantID uuid.UUID, g *ent.GoodsReceipt, po *ent.PurchaseOrder) (fully bool, err error) {
	grnLines, _ := h.orm.GoodsReceiptLine.Query().Where(entgrl.GoodsReceiptID(g.ID)).All(ctx)

	var warehouseID uuid.UUID
	if po.WarehouseID != nil {
		warehouseID = *po.WarehouseID
	}
	if g.WarehouseID != nil {
		warehouseID = *g.WarehouseID
	}
	// Neither PO nor GRN carried a warehouse → default to the operating outlet's own warehouse
	// (from X-Outlet-ID), then the tenant default. Prevents the receipt landing on the zero-UUID
	// warehouse (invisible to every outlet's POS on_hand).
	if warehouseID == uuid.Nil {
		warehouseID = h.resolveReceiptWarehouse(ctx, tenantID)
	}
	if warehouseID == uuid.Nil {
		return false, fmt.Errorf("goods receipt: no warehouse resolved for tenant %s", tenantID)
	}

	// Lot-tracking + shelf-life per received item, so we can create FIFO/FEFO lot layers on post.
	lotInfo := map[uuid.UUID]struct {
		track bool
		shelf *int
	}{}
	{
		ids := make([]uuid.UUID, 0, len(grnLines))
		for _, l := range grnLines {
			ids = append(ids, l.ItemID)
		}
		if items, e := h.orm.Item.Query().
			Where(entitem.TenantID(tenantID), entitem.IDIn(ids...)).
			Select(entitem.FieldID, entitem.FieldTrackLots, entitem.FieldIsPerishable, entitem.FieldShelfLifeDays).
			All(ctx); e == nil {
			for _, it := range items {
				lotInfo[it.ID] = struct {
					track bool
					shelf *int
				}{track: it.TrackLots || it.IsPerishable, shelf: it.ShelfLifeDays}
			}
		}
	}

	tx, err := h.orm.Tx(ctx)
	if err != nil {
		return false, err
	}
	// Atomically claim this GRN for posting: WHERE status = draft means only one caller can win
	// this transition even if two posts race (idempotency-key middleware bypassed by a different
	// key, webhook redelivery, doubled client submit). This MUST happen before any stock-mutating
	// write below — the status update used to run at the end of this function, which let a second,
	// racing poster get all the way through applyStockIn (double-crediting on_hand) before the only
	// thing stopping it, the cost layer's unique constraint, silently no-op'd deep in the loop.
	claimed, err := tx.GoodsReceipt.Update().
		Where(entgr.ID(g.ID), entgr.StatusEQ(entgr.StatusDraft)).
		SetStatus(entgr.StatusPosted).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if claimed == 0 {
		// Another request already posted this GRN — idempotent no-op, not an error.
		_ = tx.Rollback()
		h.log.Info("goods receipt already posted, skipping duplicate post", zap.String("grn_id", g.ID.String()))
		return false, nil
	}
	// Items that received real cost this GRN — recompute their standard cost once each, after
	// every line's layer is in place, rather than per-line (a GRN can carry several lines for
	// the same item).
	costRecomputeItems := make(map[uuid.UUID]struct{})
	// Selling-price changes captured on a line with price_scope=all_stock — applied after
	// commit (SetSellingPriceByItemID does its own writes, outside this transaction).
	immediatePriceChanges := make(map[uuid.UUID]float64)
	actor := actorFromContext(ctx)
	// PO lines this receipt closed (the rest will not be delivered), for the order's notes.
	var closedNow []poShortLine
	// Stock units per PO-line unit for each converted line (5 kg into g gives 1000). The bill
	// payload and the rejected-goods return price lines in the PO unit, so they divide by this.
	stockFactorByLine := make(map[uuid.UUID]float64, len(grnLines))
	for _, l := range grnLines {
		// The PO line counts in its own unit: keep the accepted quantity as entered for it,
		// before the conversion below rewrites the line into the stock unit.
		acceptedInOrderUnit := l.QuantityAccepted
		// The line was ordered in its PO line's unit (e.g. kg) which may differ from the item's
		// stock unit (g): convert quantity and unit cost before anything touches the balance or
		// the cost layer, otherwise receiving 5 kg added 5 g.
		h.convertGRNLineToStockUnit(ctx, tx, tenantID, l)
		if acceptedInOrderUnit > 0 && l.QuantityAccepted > 0 && l.QuantityAccepted != acceptedInOrderUnit {
			stockFactorByLine[l.ID] = l.QuantityAccepted / acceptedInOrderUnit
		}
		// A line where nothing was accepted (not delivered, or all rejected) moves no stock.
		if l.QuantityAccepted > 0 {
			if err = h.applyStockIn(ctx, tx, tenantID, warehouseID, l.ItemID, l.QuantityAccepted); err != nil {
				_ = tx.Rollback()
				return false, err
			}
		}
		// Create a cost layer for EVERY accepted line, not just lot-tracked/perishable items —
		// this is what lets a purchase at a new price adjust the cost of the NEW stock without
		// retroactively touching stock already on hand: consumeLots/valuation read each layer's
		// own cost_price, never a single mutable Item.cost_price. Real lot-tracked/perishable
		// items (or an explicit lot number) get a consumer-visible lot; everything else gets an
		// internal is_cost_layer row — same table, hidden from the Lots UI/labels/expiry alerts.
		if l.QuantityAccepted > 0 {
			info := lotInfo[l.ItemID]
			isRealLot := info.track || strings.TrimSpace(l.LotNumber) != ""
			lotNo := strings.TrimSpace(l.LotNumber)
			if lotNo == "" {
				lotNo = g.GrnNumber + "-" + l.ItemID.String()[:8]
			}
			lineID := l.ID
			lc := tx.InventoryLot.Create().
				SetTenantID(tenantID).SetItemID(l.ItemID).SetWarehouseID(warehouseID).
				SetLotNumber(lotNo).SetQuantity(l.QuantityAccepted).SetStatus("active").
				SetSupplierReference(g.GrnNumber).
				SetIsCostLayer(!isRealLot).
				SetReceivedAt(g.ReceivedDate).
				SetGoodsReceiptLineID(lineID)
			if l.UnitCost > 0 {
				lc = lc.SetCostPrice(l.UnitCost)
			}
			if l.ExpiryDate != nil {
				lc = lc.SetExpiryDate(*l.ExpiryDate)
			} else if info.shelf != nil && *info.shelf > 0 {
				lc = lc.SetExpiryDate(time.Now().AddDate(0, 0, *info.shelf))
			}
			if _, e := lc.Save(ctx); e != nil {
				if ent.IsConstraintError(e) {
					// Idempotent re-post: a layer for this GRN line (or this lot number) already
					// exists — not a new accounting fact, safe to skip.
					h.log.Info("cost layer already recorded for this receipt line, skipping",
						zap.String("lot", lotNo), zap.String("goods_receipt_line_id", lineID.String()))
				} else {
					// Anything else means the actual cost paid for this stock was NOT recorded —
					// that's an accounting hole, not a warning to log and move past.
					_ = tx.Rollback()
					return false, fmt.Errorf("goods receipt: create cost layer for line %s: %w", lineID, e)
				}
			} else if l.UnitCost > 0 {
				costRecomputeItems[l.ItemID] = struct{}{}
			}
			// Selling-price change captured alongside this line's cost. "new_stock_only" is
			// queued right here, in the same transaction as the layer that defines what "old
			// stock" means (trigger_before = this receipt's received_date) — old stock keeps
			// selling at its current price until every layer older than this receipt is gone.
			// "all_stock" (default) is collected and applied once the receipt itself is safely
			// committed.
			if l.NewSellingPrice != nil && *l.NewSellingPrice > 0 {
				reason := "goods receipt " + g.GrnNumber
				if l.PriceScope == "new_stock_only" {
					if h.itemsSvc != nil {
						if e := h.itemsSvc.SchedulePendingPriceChange(ctx, tx, tenantID, l.ItemID, *l.NewSellingPrice, g.ReceivedDate, reason, actor, &lineID); e != nil {
							h.log.Warn("schedule pending price change failed",
								zap.String("item_id", l.ItemID.String()), zap.Error(e))
						}
					}
				} else {
					immediatePriceChanges[l.ItemID] = *l.NewSellingPrice
				}
			}
		}
		// Register each captured serial as an available unit. Idempotent on re-post via the
		// unique (tenant,item,serial) index — duplicates are skipped, not fatal.
		for _, sn := range l.Serials {
			lineID := l.ID
			if _, e := tx.InventorySerial.Create().
				SetTenantID(tenantID).SetItemID(l.ItemID).SetWarehouseID(warehouseID).
				SetSerialNumber(sn).SetStatus("available").SetGoodsReceiptLineID(lineID).
				Save(ctx); e != nil {
				h.log.Warn("register inventory serial failed", zap.String("serial", sn), zap.Error(e))
			}
		}
		if l.PurchaseOrderLineID != nil {
			pl, uerr := tx.PurchaseOrderLine.UpdateOneID(*l.PurchaseOrderLineID).AddQuantityReceived(acceptedInOrderUnit).Save(ctx)
			if uerr != nil {
				err = uerr
				_ = tx.Rollback()
				return false, err
			}
			// The rest of this line will not come: close what is still outstanding after this
			// receipt, so the order can settle without waiting for it.
			if l.CloseRemaining {
				if rest := lineOutstanding(pl); rest > 0 {
					if _, err = tx.PurchaseOrderLine.UpdateOneID(pl.ID).AddQuantityClosed(rest).Save(ctx); err != nil {
						_ = tx.Rollback()
						return false, err
					}
					closedNow = append(closedNow, poShortLine{
						LineID: pl.ID, ItemID: pl.ItemID, Ordered: pl.QuantityOrdered, Received: pl.QuantityReceived,
						Missing: rest, UnitPrice: pl.UnitPrice,
					})
				}
			}
		}
	}
	// Recompute each received item's STANDARD cost (the pre-fill/estimate default) from its
	// active cost layers — safe to do unconditionally now, since nothing downstream reads
	// Item.cost_price for the value of stock already on hand. Best-effort per item: a failure
	// here must not roll back the stock-in that already happened.
	costChanges := make(map[uuid.UUID]*stock.CostChange, len(costRecomputeItems))
	if h.stockSvc != nil {
		for itemID := range costRecomputeItems {
			cc, ccErr := h.stockSvc.RecomputeStandardCost(ctx, tx, tenantID, itemID, "goods_receipt")
			if ccErr != nil {
				h.log.Warn("recompute standard cost failed", zap.String("item_id", itemID.String()), zap.Error(ccErr))
				continue
			}
			costChanges[itemID] = cc
		}
	}

	if err = tx.Commit(); err != nil {
		return false, err
	}

	// Recipes priced from an ingredient whose standard cost this receipt moved are recosted
	// (with their parent recipes) in the background, now that the new cost is committed.
	if h.recipeRecoster != nil {
		var changed []uuid.UUID
		for itemID, cc := range costChanges {
			if cc != nil && cc.Changed {
				changed = append(changed, itemID)
			}
		}
		h.recipeRecoster.RecostAfterCommit(ctx, tenantID, changed)
	}

	if h.auditSvc != nil {
		for _, l := range grnLines {
			cc, ok := costChanges[l.ItemID]
			if !ok || !cc.Changed {
				continue
			}
			h.auditSvc.Record(ctx, audit.Entry{
				TenantID:    tenantID,
				OutletID:    &warehouseID,
				ActorUserID: actorFromContext(ctx),
				Action:      "goods_receipt.cost_captured",
				EntityType:  "goods_receipt_line",
				EntityID:    l.ID.String(),
				Reason:      "goods receipt " + g.GrnNumber,
				Before:      map[string]any{"sku": cc.SKU, "standard_cost": cc.PreviousCost},
				After:       map[string]any{"sku": cc.SKU, "standard_cost": cc.NewCost, "received_unit_cost": l.UnitCost},
			})
		}
	}

	// Apply "all_stock"-scoped selling-price changes now that the receipt itself is safely
	// committed — this is the default behavior: a price adjusted on a new purchase applies to
	// everything, immediately, exactly like changing the price from the item screen.
	if h.itemsSvc != nil {
		for itemID, price := range immediatePriceChanges {
			if _, e := h.itemsSvc.SetSellingPriceByItemID(ctx, tenantID, itemID, price, "all_stock"); e != nil {
				h.log.Warn("apply all-stock price change from goods receipt failed",
					zap.String("item_id", itemID.String()), zap.Error(e))
			}
		}
	}

	// Recompute PO status from the lines: a line is settled once received plus closed (the
	// part that will never come) reaches what was ordered. Every line settled means received.
	poLines, _ := h.orm.PurchaseOrderLine.Query().Where(entpoline.PoID(po.ID)).All(ctx)
	fully = len(poLines) > 0
	anyReceived := false
	for _, pl := range poLines {
		if pl.QuantityReceived > 0 {
			anyReceived = true
		}
		if lineOutstanding(pl) > 0 {
			fully = false
		}
	}
	newStatus := po.Status.String()
	if fully {
		newStatus = "received"
	} else if anyReceived || len(closedNow) > 0 {
		newStatus = "partially_received"
	}
	if newStatus != po.Status.String() || len(closedNow) > 0 {
		upd := h.orm.PurchaseOrder.UpdateOneID(po.ID).SetStatus(entpo.Status(newStatus))
		if len(closedNow) > 0 {
			upd = upd.SetNotes(closeShortNote(po.Notes, closedNow, h.itemNamesByID(ctx, closedNow), "goods receipt "+g.GrnNumber, time.Now()))
		}
		if _, uerr := upd.Save(ctx); uerr != nil {
			h.log.Error("update purchase order status after goods receipt failed",
				zap.String("po_id", po.ID.String()), zap.String("status", newStatus), zap.Error(uerr))
		}
	}
	if len(closedNow) > 0 && h.auditSvc != nil {
		h.auditSvc.Record(ctx, audit.Entry{
			TenantID: tenantID, ActorUserID: actor,
			Action: "purchase_order.lines_closed", EntityType: "purchase_order", EntityID: po.ID.String(),
			Reason: "goods receipt " + g.GrnNumber,
			Before: map[string]any{"status": po.Status.String()},
			After:  map[string]any{"status": newStatus, "closed_on_receipt": g.GrnNumber, "not_delivered": shortLinesPayload(closedNow, nil)},
		})
	}

	// Accrue supplier rebate from the PO lines' rebate_percent on the quantity received so far.
	totalRebate := 0.0
	for _, pl := range poLines {
		if pl.RebatePercent > 0 {
			totalRebate += roundDecimal(pl.QuantityReceived * pl.UnitPrice * pl.RebatePercent / 100.0)
		}
	}
	totalRebate = roundDecimal(totalRebate)

	// Enriched goods_receipt.posted payload: treasury's per-GR vendor-bill subscriber needs
	// goods_receipt_id/gr_number/po_id/supplier_*/received_amount + per-GR lines (it was getting
	// none of these, so per-GR billing silently no-op'd). Unit price comes from the matching PO line.
	unitPriceByItem := make(map[uuid.UUID]float64, len(poLines))
	poLineByItem := make(map[uuid.UUID]*ent.PurchaseOrderLine, len(poLines))
	poLineByID := make(map[uuid.UUID]*ent.PurchaseOrderLine, len(poLines))
	for _, pl := range poLines {
		unitPriceByItem[pl.ItemID] = pl.UnitPrice
		poLineByItem[pl.ItemID] = pl
		poLineByID[pl.ID] = pl
	}
	// The receipt line's own PO line when it names one (an order can carry the same item twice
	// at different prices), else the item's PO line.
	poLineFor := func(l *ent.GoodsReceiptLine) *ent.PurchaseOrderLine {
		if l.PurchaseOrderLineID != nil {
			if pl, ok := poLineByID[*l.PurchaseOrderLineID]; ok {
				return pl
			}
		}
		return poLineByItem[l.ItemID]
	}
	grItemIDs := make([]uuid.UUID, 0, len(grnLines))
	for _, l := range grnLines {
		grItemIDs = append(grItemIDs, l.ItemID)
	}
	grNames, grSkus := map[uuid.UUID]string{}, map[uuid.UUID]string{}
	if items, e := h.orm.Item.Query().Where(entitem.IDIn(grItemIDs...)).All(ctx); e == nil {
		for _, it := range items {
			grNames[it.ID] = it.Name
			grSkus[it.ID] = it.Sku
		}
	}
	grLineArr := make([]map[string]any, 0, len(grnLines))
	receivedAmount := 0.0
	// stockUnitPriceByItem prices a stock unit (the rejected-goods return counts in stock units).
	stockUnitPriceByItem := make(map[uuid.UUID]float64, len(grnLines))
	for _, l := range grnLines {
		pl := poLineFor(l)
		up := unitPriceByItem[l.ItemID]
		if pl != nil {
			up = pl.UnitPrice
		}
		// The bill is in the PO line's unit: price × the quantity in that unit, never the
		// stock-unit quantity (5 kg at 350 is 1,750, not 5000 g × 350).
		factor := stockFactorByLine[l.ID]
		if factor <= 0 {
			factor = 1
		}
		qtyOrderUnit := roundDecimal(l.QuantityAccepted / factor)
		amount := roundDecimal(qtyOrderUnit * up)
		receivedAmount += amount
		stockUnitPriceByItem[l.ItemID] = up / factor
		line := map[string]any{
			"item_id":           l.ItemID,
			"sku":               grSkus[l.ItemID],
			"name":              grNames[l.ItemID],
			"quantity_received": qtyOrderUnit,
			"unit_price":        up,
			"line_total":        amount,
			"stock_quantity":    l.QuantityAccepted,
			"stock_unit_cost":   up / factor,
		}
		if pl != nil {
			line["po_line_id"] = pl.ID.String()
			line["po_line_total"] = roundDecimal(pl.QuantityOrdered * pl.UnitPrice)
		}
		addPOLineInputVAT(line, pl, amount)
		grLineArr = append(grLineArr, line)
	}
	receivedAmount = roundDecimal(receivedAmount)
	grPayload := map[string]any{
		"tenant_id":            tenantID,
		"goods_receipt_id":     g.ID.String(),
		"id":                   g.ID, // back-compat
		"gr_number":            g.GrnNumber,
		"grn_number":           g.GrnNumber, // back-compat
		"po_id":                po.ID.String(),
		"purchase_order_id":    po.ID, // back-compat
		"po_number":            po.PoNumber,
		"po_status":            newStatus,
		"supplier_id":          po.SupplierID.String(),
		"currency":             po.Currency,
		"received_amount":      receivedAmount,
		"total_rebate_accrued": totalRebate,
		"pay_term_days":        derefInt(po.PayTermDays),
		"lines":                grLineArr,
		// The day the goods arrived (may be back-dated at entry); treasury dates the vendor bill by it.
		"received_date": g.ReceivedDate.UTC().Format(time.RFC3339),
	}
	// The receiving warehouse's own outlet — lets treasury attribute the resulting vendor bill's
	// GL entry to the receiving outlet (previously dropped entirely, leaving every inventory-
	// sourced vendor bill tenant-wide/unattributed with no way to recover it after the fact).
	if warehouseID != uuid.Nil {
		if wh, werr := h.orm.Warehouse.Query().
			Where(entwarehouse.ID(warehouseID)).
			Only(ctx); werr == nil && wh.OutletID != nil {
			grPayload["outlet_id"] = wh.OutletID.String()
		}
	}
	// Carry the PO's project so treasury attributes the per-GR vendor bill to that project.
	if po.ProjectID != nil {
		grPayload["project_id"] = po.ProjectID
	}
	// A procure-for-the-job PO names the sale it buys for (quotation_id = the sale's root
	// document); treasury counts the resulting bill as goods bought for that job.
	if po.QuotationID != nil {
		grPayload["sales_document_id"] = po.QuotationID.String()
	}
	for k, v := range supplierPaymentFields(po) {
		grPayload[k] = v
	}
	// Paid on receipt (Settle now): treasury pays the bill it creates for this receipt.
	if st := grnSettlementFromMetadata(g.Metadata); st != nil {
		grPayload["settlement"] = buildGRNSettlementPayload(st, settlementLinesFromEvent(grLineArr))
	}
	h.publishOutbox(ctx, tenantID, "inventory", g.ID, "goods_receipt.posted", grPayload)
	// On full receipt, emit the enriched purchase_order.received event for treasury auto-payout.
	if fully {
		// Settled with lines that never fully came: tell treasury what was received, not ordered,
		// so it releases the budget held for the rest (same payload as closing the order short).
		if short, _ := poShortfall(poLines); len(short) > 0 {
			h.emitPurchaseOrderReceived(tenantID, po, totalRebate, map[string]any{
				"closed_short":        true,
				"close_short_reason":  "closed on goods receipt " + g.GrnNumber,
				"not_delivered":       shortLinesPayload(short, h.itemNamesByID(ctx, short)),
				"not_delivered_value": shortfallValue(short),
			})
		} else {
			h.emitPurchaseOrderReceived(tenantID, po, totalRebate)
		}
	}

	// Rejected quantities auto-open a PENDING supplier return (prefilled items/qty/unit cost)
	// awaiting manager approval — previously they were captured on the line and then silently
	// vanished (no RMA, no AP credit note) unless someone remembered to file one by hand.
	h.autoCreateReturnForRejected(ctx, tenantID, g, po, grnLines, stockUnitPriceByItem)

	return fully, nil
}

// derefInt returns the pointed-to int, or 0 when nil (for event payloads where treasury defaults).
func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// derefUUID returns the pointed-to UUID, or uuid.Nil when nil. Used for PO DTOs now that
// supplier_id/warehouse_id are optional (e.g. unassigned procure-to-order draft POs).
func derefUUID(p *uuid.UUID) uuid.UUID {
	if p == nil {
		return uuid.Nil
	}
	return *p
}

// supplierPaymentFields returns the supplier contact/payment fields treasury needs on procurement
// events (vendor bill + auto-payout). Shared by purchase_order.received and goods_receipt.posted so
// both carry identical supplier data. Requires po loaded WithSupplier(); empty map otherwise.
func supplierPaymentFields(po *ent.PurchaseOrder) map[string]any {
	m := map[string]any{}
	if po == nil || po.Edges.Supplier == nil {
		return m
	}
	s := po.Edges.Supplier
	m["supplier_name"] = s.Name
	m["supplier_contact_email"] = s.ContactEmail
	m["supplier_contact_phone"] = s.ContactPhone
	m["supplier_payment_method"] = s.PaymentMethodType
	m["supplier_mpesa_phone"] = s.MpesaPhone
	m["supplier_mpesa_business_name"] = s.MpesaBusinessName
	m["supplier_bank_account_number"] = s.BankAccountNumber
	m["supplier_bank_name"] = s.BankName
	m["supplier_tax_pin"] = s.TaxPin
	m["supplier_paystack_recipient_code"] = s.PaystackRecipientCode
	m["requires_invoice_before_payment"] = s.RequiresInvoiceBeforePayment
	m["auto_pay_enabled"] = s.AutoPayEnabled
	return m
}

// addPOLineInputVAT adds the input VAT on amount (what was received at the PO line's price) to a
// goods_receipt.posted or purchase_order.received event line, from the PO line's tax code and the
// rate it was ordered at, through the shared calculator. treasury books it on the vendor bill. A
// PO line with no tax code adds nothing and bills with no input VAT.
func addPOLineInputVAT(line map[string]any, pl *ent.PurchaseOrderLine, amount float64) {
	if pl == nil || pl.TaxCode == "" {
		return
	}
	_, tax, _ := vat.Split(amount, pl.TaxRate, pl.PriceIncludesTax)
	line["tax_code"] = pl.TaxCode
	line["tax_rate"] = pl.TaxRate
	line["tax_inclusive"] = pl.PriceIncludesTax
	line["tax_amount"] = tax
}

// emitPurchaseOrderReceived writes the enriched purchase_order.received outbox
// event (supplier payment details) that treasury consumes for auto-payout.
//
// extra is merged into the payload. With extra["closed_short"] = true (CloseShortPurchaseOrder) the
// lines carry the quantities actually received, never the ordered ones, and total_amount is what was
// received, so nothing downstream reads the never-delivered remainder as received.
func (h *InventoryExtrasHandler) emitPurchaseOrderReceived(tenantID uuid.UUID, po *ent.PurchaseOrder, totalRebate float64, extra ...map[string]any) {
	closedShort := false
	for _, e := range extra {
		if v, ok := e["closed_short"].(bool); ok && v {
			closedShort = true
		}
	}
	payload := map[string]any{
		"po_id": po.ID, "po_number": po.PoNumber, "tenant_id": tenantID,
		"supplier_id": po.SupplierID, "total_amount": po.TotalAmount, "currency": po.Currency,
		"total_rebate_accrued":        totalRebate,
		"pay_term_days":               derefInt(po.PayTermDays),
		"additional_shipping_charges": po.AdditionalShippingCharges,
	}
	// project_id (when the PO came from a project requisition) lets treasury attribute the cost
	// to the project's budget actuals.
	if po.ProjectID != nil {
		payload["project_id"] = po.ProjectID
	}
	// The tenant admin's "purchase order received" email names the supplier.
	if po.SupplierID != nil {
		if sup, serr := h.orm.Supplier.Get(context.Background(), *po.SupplierID); serr == nil {
			payload["supplier_name"] = sup.Name
		}
	}
	// The PO's own receiving warehouse's outlet — same purpose as goods_receipt.posted's outlet_id
	// (this event is only the FALLBACK path for inventory deployments with no per-GR events, but
	// it deserves the same attribution).
	if po.WarehouseID != nil {
		if wh, werr := h.orm.Warehouse.Query().
			Where(entwarehouse.ID(*po.WarehouseID)).
			Only(context.Background()); werr == nil && wh.OutletID != nil {
			payload["outlet_id"] = wh.OutletID.String()
		}
	}
	for k, v := range supplierPaymentFields(po) {
		payload[k] = v
	}

	// Itemize the receipt so treasury can build a line-level vendor bill: one entry per PO line
	// with the item's name/sku, received quantity and unit price.
	if poLines, err := h.orm.PurchaseOrderLine.Query().Where(entpoline.PoID(po.ID)).All(context.Background()); err == nil && len(poLines) > 0 {
		itemIDs := make([]uuid.UUID, 0, len(poLines))
		for _, l := range poLines {
			itemIDs = append(itemIDs, l.ItemID)
		}
		names := map[uuid.UUID]string{}
		skus := map[uuid.UUID]string{}
		if items, e := h.orm.Item.Query().Where(entitem.IDIn(itemIDs...)).All(context.Background()); e == nil {
			for _, it := range items {
				names[it.ID] = it.Name
				skus[it.ID] = it.Sku
			}
		}
		lineArr := make([]map[string]any, 0, len(poLines))
		receivedTotal := 0.0
		for _, l := range poLines {
			qty := l.QuantityReceived
			if qty <= 0 && !closedShort {
				qty = l.QuantityOrdered
			}
			if closedShort && qty <= 0 {
				continue
			}
			receivedTotal += qty * l.UnitPrice
			line := map[string]any{
				"item_id":    l.ItemID,
				"sku":        skus[l.ItemID],
				"name":       names[l.ItemID],
				"quantity":   qty,
				"unit_price": l.UnitPrice,
			}
			addPOLineInputVAT(line, l, qty*l.UnitPrice)
			lineArr = append(lineArr, line)
		}
		payload["lines"] = lineArr
		if closedShort {
			payload["total_amount"] = roundDecimal(receivedTotal)
		}
	}
	for _, e := range extra {
		for k, v := range e {
			payload[k] = v
		}
	}

	go func() {
		evt := &events.Event{
			ID: uuid.New(), TenantID: tenantID, AggregateType: "inventory",
			AggregateID: po.ID, EventType: "purchase_order.received", Payload: payload, Timestamp: time.Now().UTC(),
		}
		raw, e := evt.ToJSON()
		if e != nil {
			return
		}
		_, _ = h.orm.OutboxEvent.Create().
			SetID(evt.ID).SetTenantID(tenantID).SetAggregateType(evt.AggregateType).
			SetAggregateID(evt.AggregateID.String()).SetEventType(evt.EventType).
			SetPayload(json.RawMessage(raw)).SetStatus("PENDING").SetCreatedAt(evt.Timestamp).
			Save(context.Background())
	}()
}

// MatchPurchaseOrder handles GET /inventory/purchase-orders/{poID}/match.
// 3-way match: ordered (PO) ↔ received (PO line quantity_received) ↔ invoiced
// (passed in by the caller, since invoices are owned by treasury).
//
//	@Summary  3-way match for a purchase order
//	@Tags     Procurement
//	@Produce  json
//	@Param    poID          path   string  true   "Purchase order ID"
//	@Param    invoiced_qty  query  number  false  "Total invoiced quantity"
//	@Param    invoice_total query  number  false  "Invoice total amount"
//	@Success  200  {object}  map[string]interface{}
//	@Security bearerAuth
//	@Router   /{tenant}/inventory/purchase-orders/{poID}/match [get]
func (h *InventoryExtrasHandler) MatchPurchaseOrder(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	poID, err := uuid.Parse(chi.URLParam(r, "poID"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "Invalid purchase order ID")
		return
	}
	po, err := h.orm.PurchaseOrder.Query().Where(entpo.ID(poID), entpo.TenantID(tenantID)).Only(r.Context())
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Purchase order not found")
		return
	}
	poLines, _ := h.orm.PurchaseOrderLine.Query().Where(entpoline.PoID(po.ID)).All(r.Context())
	invoicedQty, _ := strconv.Atoi(r.URL.Query().Get("invoiced_qty"))
	invoiceTotal, _ := strconv.ParseFloat(r.URL.Query().Get("invoice_total"), 64)

	type lineMatch struct {
		ItemID   uuid.UUID `json:"item_id"`
		Ordered  float64   `json:"ordered"`
		Received float64   `json:"received"`
		Status   string    `json:"status"`
	}
	lineMatches := make([]lineMatch, 0, len(poLines))
	totalOrdered, totalReceived, totalClosed := 0.0, 0.0, 0.0
	for _, pl := range poLines {
		totalOrdered += pl.QuantityOrdered
		totalClosed += pl.QuantityClosed
		totalReceived += pl.QuantityReceived
		st := "matched"
		switch {
		case pl.QuantityReceived > pl.QuantityOrdered:
			st = "over_received"
		case pl.QuantityReceived < pl.QuantityOrdered && lineOutstanding(pl) == 0:
			st = "closed_short" // the rest was closed as never coming; bill only what arrived
		case pl.QuantityReceived < pl.QuantityOrdered:
			st = "under_received"
		}
		lineMatches = append(lineMatches, lineMatch{ItemID: pl.ItemID, Ordered: pl.QuantityOrdered, Received: pl.QuantityReceived, Status: st})
	}

	header := "matched"
	switch {
	case totalReceived > totalOrdered:
		header = "over_received"
	case totalReceived+totalClosed < totalOrdered:
		header = "under_received"
	}
	// price/qty variance vs the invoice figures the caller supplied (from treasury).
	if invoiceTotal > 0 && invoiceTotal != po.TotalAmount {
		header = "price_variance"
	}
	if invoicedQty > 0 && float64(invoicedQty) != totalReceived {
		header = "qty_variance"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"purchase_order_id": po.ID,
		"po_number":         po.PoNumber,
		"ordered_total":     totalOrdered,
		"received_total":    totalReceived,
		"po_amount":         po.TotalAmount,
		"invoiced_qty":      invoicedQty,
		"invoice_total":     invoiceTotal,
		"status":            header,
		"lines":             lineMatches,
	})
}

func (h *InventoryExtrasHandler) loadGRN(w http.ResponseWriter, r *http.Request) (uuid.UUID, *ent.GoodsReceipt, bool) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return uuid.Nil, nil, false
	}
	grnID, err := uuid.Parse(chi.URLParam(r, "grnID"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ID", "Invalid GRN ID")
		return uuid.Nil, nil, false
	}
	g, err := h.orm.GoodsReceipt.Query().Where(entgr.ID(grnID), entgr.TenantID(tenantID)).Only(r.Context())
	if err != nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Goods receipt not found")
		return uuid.Nil, nil, false
	}
	return tenantID, g, true
}
