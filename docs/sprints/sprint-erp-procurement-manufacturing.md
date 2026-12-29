# Sprint: Absorb ERP Procurement + Manufacturing — inventory-api

**Created:** 2026-06-03
**Status:** ✅ Feature-complete (2026-06-04, inventory-api + inventory-ui). Procurement, manufacturing and fixed-assets shipped end-to-end. Remaining: domain RBAC codes, depreciation close-loop (book-value sync + scheduler), RFQ/approval-matrix, fractional-qty precision.

## Shipped 2026-06-04 (parity hardening + frontend)

Backend (inventory-api, `main`):
- **Procurement:** requisition request-type persistence (inventory/external/service line fields); `ConvertRequisitionToPO` branches by type (service → ServiceDelivery); **GoodsReceipt/GoodsReceiptLine** entities + migration; GRN create/post (warehouse-scoped stock-in of accepted qty, `PurchaseOrderLine.quantity_received` bump, PO status recompute, enriched `purchase_order.received` on full receipt); **3-way match** endpoint; **supplier-performance auto-compute** (spend/on-time/defect/lead-time from PO+GRN).
- **Manufacturing:** `Recipe.requires_qc`, `ProductionBatch.scrap_quantity`+`unit_cost`, `BatchRawMaterial.cost` (migration); material-availability pre-check + `/manufacturing/material-check`; per-material cost on start; cost rollup + QC gate + scrap on complete; dashboard enriched (completion rate, scrap, recent batches).
- **Assets:** audit starts in-progress + `CompleteAssetAudit`; transfer **approval gate** (`ApproveAssetTransfer`); `asset.item_id` link; `depreciation_due` event carries `period`+`currency`; `asset-dashboard` endpoint.

Frontend (inventory-ui, `master`): requisition type-gating form; asset detail + lifecycle UIs (maintenance/transfers w/ approve/disposals/insurance/audits) + categories page + asset analytics; returns + contracts UIs; procurement analytics + supplier scorecard (+recompute); GoodsReceipts list + receive dialog + post + 3-way-match panel; manufacturing recipe selector + material banner + batch detail + QC UI + analytics. Sidebar entries for all. Detergent demo data seeded for `codevertex-demo`.

### Implementation status 2026-06-03 (local commits, unpushed)
**Backends implemented + `go build`/`vet` clean:**
- Procurement (PROC-MIG ✅ entities): requisitions (CRUD + submit/review/approve/reject + convert-to-PO), contracts (+activate/terminate/link), purchase-returns (+approve → stock-out), supplier-performance (list/record), service-delivery, procurement dashboard. Commits `0bade62`,`ded94c7`,`8169771`.
- Manufacturing (MFG-MIG ✅): production batch lifecycle (create/start/complete/cancel), recipe BOM explosion, QC (+auto-fail), dashboard. Stock effects applied in-process (start→consume raw materials, complete→finished-goods receipt). Commit `79d8910`,`0b9d02d`.
- Documents: `internal/modules/documents` — DocumentSequence (per-tenant atomic numbering) + branded PO PDF (go-pdf/fpdf, branding from auth cache) + `GET /inventory/purchase-orders/{id}/pdf`. Commit `b3fe809`.
- Fixed-asset register (inventory owns; depreciation→treasury): 8 schemas + handlers (assets/categories CRUD, maintenance/transfer/disposal/insurance/audit/reservation, `depreciation-run`→`inventory.asset.depreciation_due`). Commit `073267e`.
- Atlas migrations generated for all (procurement/manufacturing, document_sequence, asset_register). swagger regenerated (`0b9d02d`).

**Still pending (not production-complete):**
- [ ] Domain-specific RBAC permissions (currently reuse generic `items.*`).
- [x] GRN (distinct goods-receipt + 3-way match) — shipped 2026-06-04. RFQ/sourcing still pending.
- [ ] RFQ + approval-matrix + PO amendment.
- [ ] OpenAPI annotations for the new endpoints (swag regen runs but new routes are undocumented until annotated).
- [ ] Handler/integration tests (INV-ERP-17).
- [ ] erd.md/integrations.md/architecture.md detail for the new entities.
- [x] inventory-ui pages (procurement/manufacturing/assets) — shipped 2026-06-04.
- [x] treasury: consume `inventory.asset.depreciation_due` → FixedAssetDepreciation + GL — already implemented (treasury `internal/modules/assets`). Inventory now sends `period`+`currency`.
- [x] Depreciation in register and ledger (2026-12-29): the monthly run writes the month's amount to the register and sends the same amount to treasury in one transaction, so no event back from treasury is needed. See `docs/fixed-assets.md`.
- [ ] Fractional-qty precision: `InventoryBalance` on_hand/available are `int` → fractional chemical consumption truncates; switch to float or consume INGREDIENT in base units (cross-service: POS/ordering read balances).

### Progress 2026-06-03 (commit af925ac, local)
- ✅ Ent schemas added (compile + `go build` clean): `requisition`(+line), `contract`(+order_link), `purchase_return`(+line), `supplier_performance`, `service_delivery` (Procurement); `production_batch`, `batch_raw_material`, `quality_check` (Manufacturing).
- ✅ Atlas migration `internal/ent/migrate/migrations/20260603162054_add_procurement_manufacturing.sql` (11 tables + indexes/FKs), generated via the documented PG17 diff workflow.
- ⏳ Next: module services + HTTP handlers + route registration (app.go/router), RBAC perms, NATS events (PROC-MIG-08 / MFG-MIG-05), `swag init`, inventory-ui screens; then ERP-side removal.
**Goal:** Make inventory-service the single owner of Procurement and Manufacturing so the ERP `procurement/*` and `manufacturing/*` Django apps (and `ecommerce/product`+`stockinventory`+`vendor`) can be fully deleted with no inventory/procurement/manufacturing data left in the ERP.

## Context & decision (2026-06-03)

The ERP is being decomposed. Inventory is fully owned by inventory-service. Audit found:
- ERP `procurement` already partially exists in inventory-service (purchase orders + suppliers) → **move the entire procurement workflow to inventory-service**; remove from ERP.
- ERP `manufacturing` data is ~90% inventory-owned (BOM=recipe, raw materials/finished goods=stock, units) with only `User` (auth) and `Branch` (outlet) as external refs → **inventory-service is the best home**; remove from ERP.

The ERP will retain **no** procurement/manufacturing/inventory workflows or data, and **no** reference-ID shims (per decision: decisive full delete).

## Equivalence already covered in inventory-service

| ERP entity | inventory-service equivalent | Status |
|---|---|---|
| `product.Products` / `Category` / `ProductImages` | `item` / `itemcategory` / `itemasset` | ✅ exists |
| `stockinventory.Variations` / `Unit` / `Warranties` | `itemvariant` / `unit` / `warranty` | ✅ exists |
| `stockinventory.StockInventory` / `StockTransfer` / `StockAdjustment` / `StockTransaction` | `inventorybalance` / `stocktransfer` / `stockadjustment` / `consumption` | ✅ exists |
| `vendor.Vendor` | `supplier` | ✅ exists |
| `procurement.purchases.PurchaseOrder` / lines | `purchaseorder` / `purchaseorderline` | ✅ exists |
| `manufacturing.ProductFormula` / `FormulaIngredient` | `recipe` / `recipeingredient` | ✅ exists |
| `manufacturing.RawMaterialUsage` / `BatchRawMaterial` | `consumption` | ✅ exists |
| `manufacturing.ManufacturingAnalytics` (cost variance) | `foodcostvariance` | ✅ partial |

## Gaps to implement (entities + handlers + events + Atlas migrations + swagger)

### Procurement (PROC-MIG)
- [ ] **PROC-MIG-01:** `requisition` + `requisition_line` (ERP `procurement.requisitions.ProcurementRequest` / `RequestItem`) — request → approval → PO conversion.
- [ ] **PROC-MIG-02:** `contract` + `contract_order_link` (ERP `procurement.contracts.Contract` / `ContractOrderLink`).
- [ ] **PROC-MIG-03:** `purchase_return` + `purchase_returned_item` (ERP `procurement.purchases.PurchaseReturn` / `PurchaseReturnedItem`) — supplier RMA.
- [ ] **PROC-MIG-04:** `supplier_performance` (ERP `procurement.supplier_performance.SupplierPerformance`) — rating/scorecard on existing `supplier`.
- [ ] **PROC-MIG-05:** `service_delivery` (ERP `procurement.requisitions.ServiceDelivery`) — services receipt.
- [ ] **PROC-MIG-06:** `purchase_order_payment` linkage → reference treasury-api payment intents (event/S2S), not a local finance copy.
- [ ] **PROC-MIG-07:** Procurement analytics endpoints (parity with ERP `procurement/analytics`).
- [ ] **PROC-MIG-08:** Events: `inventory.purchase_order.created/received`, `inventory.requisition.approved`, `inventory.goods.received` (→ treasury vendor bill, → stock receipt already internal).

### Manufacturing (MFG-MIG)
- [ ] **MFG-MIG-01:** `production_batch` (work order) — ERP `manufacturing.ProductionBatch` (formula→batch, qty, branch/outlet, supervisor, status FSM).
- [ ] **MFG-MIG-02:** `batch_raw_material` — consumption of raw materials per batch (links to `consumption`/stock backflush).
- [ ] **MFG-MIG-03:** `quality_check` — ERP `manufacturing.QualityCheck` (per batch, inspector, result).
- [ ] **MFG-MIG-04:** Confirm `recipe`/`recipeingredient` cover `ProductFormula`/`FormulaIngredient` (output unit, yield, costing); extend if needed.
- [ ] **MFG-MIG-05:** Finished-goods receipt on batch completion → stock increment (internal) + `inventory.production.completed` event.
- [ ] **MFG-MIG-06:** Manufacturing analytics (extend `foodcostvariance`): batch cost, yield variance.

### Cross-cutting
- [ ] **XMIG-01:** RBAC permissions/roles for procurement + manufacturing in inventory-service.
- [ ] **XMIG-02:** `go generate ./internal/ent` + Atlas diff migrations (never hand-edit), `swag init`, `go build/test`.
- [ ] **XMIG-03:** inventory-ui screens for procurement + manufacturing (or confirm coverage).
- [ ] **XMIG-04:** Update `plan.md`, `erd.md`, `integrations.md`, `architecture.md`.

## ERP removal (after the above are production-ready)

Delete Django apps + migrations + urls + INSTALLED_APPS entries and all importers:
- `ecommerce/product`, `ecommerce/stockinventory`, `ecommerce/vendor`
- `procurement/*` (analytics, contracts, orders, purchases, requisitions, services, supplier_performance)
- `manufacturing/*`
- Strip inventory/product/stock coupling from **kept** modules: `core` (models/tasks/views/analytics), `core_orders/utils`, `hrm/employees/views`. (finance/crm/ecommerce.order/pos couplings are removed with those domains.)
- ERP-UI: remove inventory/products/procurement/manufacturing routes, views, services, menu; add external links to inventory-ui.

## References
- [Ownership map] ../../../../shared-docs/CROSS-SERVICE-DATA-OWNERSHIP.md
- [ERP Module Removal Plan](../../../../erp/erp-api/docs/module-removal-plan.md)
- [inventory-api ERP gaps](./sprint-erp-gaps.md)

## Purchase returns workflow (fixed 2026-09-25)

Tenant report (boi-enterprises): a purchase return showed as **SOLD** in the item's stock history, its date came out as the 24th instead of the 25th, the return did not record which outlet/location the goods left from, and the returned items were not shown anywhere.

How it works now:

- **Create** (`POST /inventory/purchase-returns`): header and lines save in one transaction. Every line must be a real item of the tenant with a quantity above zero (quantities are decimal, same as goods receipt lines). `warehouse_id` records the location the goods leave from; when omitted it defaults to the operating outlet's warehouse (X-Outlet-ID), then the tenant default. `date_returned` is a calendar day (`YYYY-MM-DD`, stored at 00:00 UTC) and cannot be in the future.
- **Approve** (`POST /inventory/purchase-returns/{id}/approve`): the pending to approved flip is claimed atomically, so a double click can never take stock out twice (a second approve gets 409). Each line leaves stock as a `purchase_return` **stock adjustment** referencing the return number, not through the sales consumption path. The stock ledger therefore labels it "Purchase Return" with the return number and supplier. `purchase_return` is excluded from `stock.adjusted` GL events (treasury values the return through the vendor credit note) and treasury's eTIMS subscriber already skips `stock.updated` with that reason (the approved event carries the return-to-supplier stockIO 12). The approved event now also carries `date_returned`, `supplier_name`, `reason`, `warehouse_id`/`outlet_id` and per-item `item_name`/`sub_total` so treasury can raise an itemised credit note dated on the return day.
- **List / Get**: the DTO carries `supplier_name`, `warehouse_name`, `outlet_id`, `date_returned_day`, `item_count`, `total_quantity`, `items_summary` and the full `lines` (item name, SKU, qty, unit cost, sub-total). Filters: `supplier_id`, `warehouse_id`, `outlet_id` (also matches older returns that only carry their goods receipt's warehouse), `search` (return number). The PDF shows the location.
- **Legacy rows**: returns approved before this fix wrote `ConsumptionLine` rows with reason `purchase_return`. The stock ledger reclassifies them at read time (Purchase Return, real return number and supplier) and the ingredient utilization report excludes them. Their `item_consumption_daily` rollups still include them (not rewritten).
- Schema: `purchase_returns.warehouse_id` (new, indexed with tenant), `purchase_return_lines.quantity` widened to double precision, `stock_adjustments.reason` gained `purchase_return` (migration `20260925120000_purchase_return_warehouse_and_decimal_qty.sql`).

## Service / repair destination (2026-10-21)

Tenants sometimes send in-stock devices (swollen battery, a fault that develops in stock) to a trusted technician, service centre or care centre instead of the supplier. The goods leave stock but stay the tenant's and are expected back repaired. A purchase return now has a `destination`: `supplier` (the classic return, credited by treasury) or `service` (a repair order).

Decisions: the provider is free text in `purchase_returns.metadata` (`service_provider`, `service_contact`, `fault`), so no supplier or accounts payable record is involved. Items away leave on-hand and valuation and are reported separately (`GET /inventory/purchase-returns/service-summary`). Cost is kept so it can be restored on return.

Flow:

- **Create** (`POST /inventory/purchase-returns` with `destination=service`): `service_provider` is required, `service_contact`, `fault` and `expected_back_date` are optional. Supplier and PO are ignored, `return_amount_due` is 0, and a line left at zero is valued at the item cost price. This is the cost snapshot used on return.
- **Approve** (same endpoint and approval module as a supplier return): each line leaves stock as a `service_out` adjustment and `service_status` becomes `out`. The event is `inventory.service_order.sent`. `inventory.purchase_return.approved` is NOT published, so treasury raises no vendor credit note and no eTIMS return movement.
- **Receive back** (`POST /inventory/purchase-returns/{id}/receive`): per line `returned_qty` and `written_off_qty`, never more than is outstanding (guarded per line on the values read, so a double submit or two people at once get 409). Everything settled re-enters stock as `service_in` with a new cost layer at the snapshot cost (`AdjustStockRequest.CostLayerUnitCost`); the unrepairable part is then written off as `damaged`, which is the only step that reaches the GL (wastage at the layer cost) and the eTIMS adjustment-out. `service_status` moves `out`, `partial`, then `returned` or `written_off`. Event: `inventory.service_order.returned`.
- **List filters**: `destination`, `service_status` (comma separated), `overdue=true` with `today=YYYY-MM-DD` (the caller's local day). **Summary**: open orders, units and cost away, overdue orders and units, top providers, capped at 2000 open orders (`truncated`).
- **Reserved reasons**: `service_out` and `service_in` are rejected on the manual adjust, legacy adjust and bulk adjust endpoints (`RESERVED_REASON`). `glPostableReason` excludes both. Treasury's `EtimsStockSubscriber.handle` skips both (`skipStockUpdatedReason`). Analytics top-items and stock-trends exclude them from movement.
- **Stock history**: rows read "Sent for Repair" and "Returned from Repair" with the order number and the provider as counterparty; the summary has `sent_for_repair` and `returned_from_repair`.
- **Documents**: the PDF, CSV and XLSX of a service order is a "Service / Repair Order" (provider, fault, expected day, cost value) with no debit note wording or credit status.

Audit fixes made in the same change:

- Approving a return is all or nothing. If any line cannot be taken out of stock, the lines already taken out are reversed (`runStockMoves`, `inverseMove`) and the approval claim is undone (409 `STOCK_OUT_FAILED`). Before, the return stayed approved with only some items out and only a warning.
- `AdjustStock` leaked its transaction when asked to adjust a SERVICE-type item (the deferred rollback keyed on an error variable that was never set). It now rolls back.
- The list's outlet and warehouse filter used an unbounded list of goods receipt ids; it is now a subselect, and a failing count is reported instead of ignored.
- The PDF looked up each line's lot one by one; lots are read in one query. Supplier lookups in the PDF, approval and stock history are now scoped to the tenant.
- Analytics top-items sums movement in SQL (one row per item) and stock-trends reads only the two columns it needs, instead of loading every adjustment.

Schema (migration `20261021132441_purchase_return_service_destination.sql`, all columns nullable or with SQL defaults, so existing rows are supplier returns): `purchase_returns.destination`, `service_status`, `expected_back_date`, `metadata`, index `(tenant_id, destination, service_status, expected_back_date)`; `purchase_return_lines.received_back_qty`, `written_off_qty`; `stock_adjustments.reason` gained `service_out` and `service_in` (plain varchar, no CHECK).

Not done on purpose: lot-targeted repair (the send-out draws cost layers in the tenant's costing order, as any other stock-out), and a notification for overdue orders (the Returns page shows them; a notifications template can subscribe to `inventory.service_order.sent` later).
