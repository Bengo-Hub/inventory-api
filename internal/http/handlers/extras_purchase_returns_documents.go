package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entgr "github.com/bengobox/inventory-service/internal/ent/goodsreceipt"
	entlot "github.com/bengobox/inventory-service/internal/ent/inventorylot"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	entpr "github.com/bengobox/inventory-service/internal/ent/purchasereturn"
	entprline "github.com/bengobox/inventory-service/internal/ent/purchasereturnline"
	entsupplier "github.com/bengobox/inventory-service/internal/ent/supplier"
	"github.com/bengobox/inventory-service/internal/modules/documents"
)

// GeneratePurchaseReturnPDF renders a branded supplier purchase-return (debit note) PDF, or a
// service / repair order for destination=service
// (GET /inventory/purchase-returns/{returnID}/pdf). Reuses the return's already-minted
// return_number (issued at creation via documents.DocTypePurchaseReturn).
//
//	@Summary      Generate a branded purchase return (debit note) or service order PDF
//	@Tags         Procurement
//	@Produce      application/pdf
//	@Param        returnID  path      string  true  "Purchase return ID"
//	@Success      200       {file}    binary
//	@Failure      400       {object}  map[string]string
//	@Failure      404       {object}  map[string]string
//	@Failure      500       {object}  map[string]string
//	@Security     bearerAuth
//	@Router       /{tenant}/inventory/purchase-returns/{returnID}/pdf [get]
func (h *InventoryExtrasHandler) GeneratePurchaseReturnPDF(w http.ResponseWriter, r *http.Request) {
	if h.docSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "DOC_SVC_UNAVAILABLE", "Document service not configured")
		return
	}
	tenantID, pr, ok := h.loadPurchaseReturn(w, r)
	if !ok {
		return
	}
	format, ok := docFormatFromQuery(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	lines, _ := h.orm.PurchaseReturnLine.Query().
		Where(entprline.PurchaseReturnID(pr.ID), entprline.TenantID(tenantID)).All(ctx)

	poNumber, currency := "", ""
	if pr.PurchaseOrderID != nil {
		if po, e := h.orm.PurchaseOrder.Query().
			Where(entpo.ID(*pr.PurchaseOrderID), entpo.TenantID(tenantID)).Only(ctx); e == nil {
			poNumber, currency = po.PoNumber, po.Currency
		}
	}
	grnNumber := ""
	if pr.GoodsReceiptID != nil {
		if g, e := h.orm.GoodsReceipt.Query().
			Where(entgr.ID(*pr.GoodsReceiptID), entgr.TenantID(tenantID)).Only(ctx); e == nil {
			grnNumber = g.GrnNumber
		}
	}

	supplierName := ""
	var supplierAddr []string
	if pr.SupplierID != nil {
		if sup, e := h.orm.Supplier.Query().Where(entsupplier.TenantID(tenantID), entsupplier.ID(*pr.SupplierID)).Only(ctx); e == nil {
			supplierName = sup.Name
			if sup.Address != "" {
				supplierAddr = strings.Split(sup.Address, "\n")
			}
		}
	}

	// One query for every lot number on the return, not one per line.
	lotIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.LotID != nil {
			lotIDs = append(lotIDs, *l.LotID)
		}
	}
	lotNumbers := map[uuid.UUID]string{}
	if len(lotIDs) > 0 {
		if lots, e := h.orm.InventoryLot.Query().
			Where(entlot.TenantID(tenantID), entlot.IDIn(uniqueUUIDs(lotIDs)...)).
			Select(entlot.FieldID, entlot.FieldLotNumber).All(ctx); e == nil {
			for _, lot := range lots {
				lotNumbers[lot.ID] = lot.LotNumber
			}
		}
	}

	itemCache, skuCache := map[uuid.UUID]string{}, map[uuid.UUID]string{}
	items := make([]documents.PurchaseReturnDocLine, 0, len(lines))
	for _, l := range lines {
		sub := h.itemSKU(ctx, tenantID, l.ItemID, skuCache)
		if l.LotID != nil && lotNumbers[*l.LotID] != "" {
			sub = joinDetail(sub, "Lot "+lotNumbers[*l.LotID])
		}
		line := documents.PurchaseReturnDocLine{
			Desc:    ifEmptyStr(h.itemName(ctx, tenantID, l.ItemID, itemCache), l.ItemID.String()),
			SubDesc: sub,
			Qty:     formatQty(l.Quantity),
			Amount:  formatMoney(l.SubTotal),
		}
		// The entity stores only the line sub-total, so the unit price is derived (and omitted
		// entirely for a zero-quantity line rather than dividing by zero).
		if l.Quantity > 0 {
			line.UnitPrice = formatMoney(l.SubTotal / l.Quantity)
		}
		items = append(items, line)
	}

	doc := documents.PurchaseReturnDoc{
		Branding:            h.docSvc.GetBranding(ctx, tenantID, h.docSvc.WarehouseOutlet(ctx, tenantID, pr.WarehouseID)),
		ReturnNumber:        pr.ReturnNumber,
		Date:                pr.DateReturned.Format("02 January 2006"),
		Currency:            currency,
		PaymentStatus:       string(pr.PaymentStatus),
		Reason:              pr.Reason,
		PurchaseOrderNumber: poNumber,
		GrnNumber:           grnNumber,
		Location:            h.purchaseReturnLocationLabel(ctx, tenantID, pr),
		SupplierName:        supplierName,
		SupplierAddr:        supplierAddr,
		Items:               items,
		ReturnAmount:        formatMoney(pr.ReturnAmount),
		PreparedBy:          h.resolveUserLabel(ctx, tenantID, pr.AddedBy, ""),
	}
	if pr.Destination == entpr.DestinationService {
		// A repair order claims no credit: drop the supplier and credit status, show the provider.
		doc.Service = true
		doc.PaymentStatus = ""
		doc.SupplierName, doc.SupplierAddr = "", nil
		doc.ServiceProvider = serviceProviderOf(pr.Metadata)
		doc.ServiceContact, _ = pr.Metadata["service_contact"].(string)
		doc.Fault, _ = pr.Metadata["fault"].(string)
		if pr.ExpectedBackDate != nil {
			doc.ExpectedBack = pr.ExpectedBackDate.UTC().Format("02 January 2006")
		}
		doc.ServiceStatus = serviceStatusLabel(pr.ServiceStatus)
	}
	// Only surface an outstanding-credit row when some of the claim is genuinely unsettled.
	if pr.ReturnAmountDue > 0.0049 {
		doc.AmountDue = formatMoney(pr.ReturnAmountDue)
	}
	// A return is approved once it is marked paid (approvePurchaseReturnCore). The PDF prints the
	// approver's signature as kept at approval.
	doc.ApprovedBy, doc.ApprovedBySignature = h.documentApprover(ctx, tenantID, "purchase_return", pr.ID,
		pr.PaymentStatus == entpr.PaymentStatusPaid, format == "pdf")

	var fileBytes []byte
	var err error
	switch format {
	case "csv":
		fileBytes, err = documents.RenderPurchaseReturnCSV(doc)
	case "xlsx":
		fileBytes, err = documents.RenderPurchaseReturnXLSX(doc)
	default:
		fileBytes, err = documents.RenderPurchaseReturnPDF(doc)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "DOC_RENDER_FAILED", "Failed to render purchase return document")
		return
	}
	writeDocFile(w, pr.ReturnNumber, format, fileBytes)
}

// purchaseReturnLocationLabel names the warehouse a return's goods leave from for the printed
// document (blank when none resolves, which drops the row).
func (h *InventoryExtrasHandler) purchaseReturnLocationLabel(ctx context.Context, tenantID uuid.UUID, pr *ent.PurchaseReturn) string {
	whID := uuid.Nil
	if pr.WarehouseID != nil {
		whID = *pr.WarehouseID
	} else if pr.GoodsReceiptID != nil {
		if g, e := h.orm.GoodsReceipt.Query().
			Where(entgr.ID(*pr.GoodsReceiptID), entgr.TenantID(tenantID)).Only(ctx); e == nil && g.WarehouseID != nil {
			whID = *g.WarehouseID
		}
	}
	if whID == uuid.Nil {
		return ""
	}
	return h.warehouseNamesByID(ctx, tenantID, []uuid.UUID{whID})[whID]
}
