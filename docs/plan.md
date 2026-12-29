# Inventory API - MVP Plan

**Last updated:** 2026-05-22

**March 20 update:** Added item CRUD endpoints (`GET /items`, `POST /items`, `PUT /items/{sku}`), category listing (`GET /categories`), and `ListItems`/`ListCategories` service methods. Warehouse seed now uses deterministic UUID matching ordering-backend's outlet UUID formula for cross-service ID alignment. These endpoints enable ordering-backend and pos-api to create/verify inventory items via REST when users add menu items from the UI.
**MVP deadline:** 2026-03-27
**Tenant:** urban-loft (Urban Loft Cafe)
**Active outlet:** Busia (main)
**Production domain:** `inventoryapi.codevertexafrica.com`

---

## Current State (2026-05-21)

Sprint 1 + Sprint 2 + ERP Gaps sprint are substantially complete. The following is the actual shipped state:

**Ent Schemas (38 files):** item, warehouse, inventorybalance, inventorylot, reservation (consumption), recipe, recipeingredient, unit, supplier, purchaseorder, purchaseorderline, stockadjustment, stocktransfer, stocktransferline, itemcategory, itemvariant, itemasset, itemtranslation, variantattribute, modifiergroup, modifieroption, bundle, bundlecomponent, customfielddefinition, customfieldvalue, warranty, outboxevent, rate_limit_config, service_config, tenant, inventory_role, inventory_permission, inventory_user, user_role_assignment, role_permission, warehouselocation, pricingtier, itempricing

**HTTP Handlers:** inventory.go, warehouse.go, warehouse_location.go, pricing_tier.go, transfers.go, user.go, rbac.go, media.go, modifiers.go

**RBAC:** 4 roles (`inventory_admin`, `warehouse_manager`, `stock_clerk`, `viewer`), 99 permissions. JIT user provisioning wired. Role assignment API: POST/GET/DELETE `/rbac/assignments`.

**Event Consumers:** `ordering.order.completed` → auto-consume reservation; `ordering.order.cancelled` → auto-release; `pos.sale.finalized` → BOM backflush; `ordering.return.approved` + `pos.return.completed` → restock.

**Event Publishers:** `inventory.stock.updated`, `inventory.reservation.confirmed`, `inventory.reservation.released`, `inventory.stock.consumed`, `inventory.stock.low`, `inventory.stock.out` (all via outbox pattern).

**inventory-ui:** ✅ Complete — SSO, multi-outlet, all pages data-integrated including post-MVP Phase 15 pages (recipe viewer, POs, suppliers, transfers, lots, reservations, warehouse locations, pricing tiers). Full CRUD added: Items (create/edit/delete from catalog), Warehouses (create/edit/delete + locations tree), PO creation dialog with ItemSearchInput, delete actions on categories/units/suppliers, ItemSearchInput autocomplete in adjustments and transfers. URL prefix bugs fixed in modifiers and settings. Standalone modifier-group list/get endpoints added.

---

## MVP Scope Status (2026-05-21)

### P0 - Must Ship

| # | Task | Status |
|---|------|--------|
| 1 | Recipe/BOM mapping: seed recipes linking menu-item SKUs to raw ingredient items | ⚠️ Schema seeded; menu-item recipe rows pending (S2-01) |
| 2 | BOM-aware stock check: availability endpoint resolves recipe ingredients | ✅ Done |
| 3 | Seed data alignment: all 39 SKUs match ordering-backend | ✅ Done |
| 4 | Reservation-to-consumption flow (`order.completed` consumer) | ✅ Done |
| 5 | Atlas migration transition | ✅ Done |
| 6 | Integration test: full reservation → consume lifecycle | ❌ Not started |
| 7 | NATS event publishing | ✅ Done |

### P1 - Should Ship

| # | Task | Status |
|---|------|--------|
| 8 | Platform admin vs tenant admin RBAC seed | ⚠️ 4 roles seeded; `platform_admin` distinction pending |
| 9 | Stock adjustment endpoint | ✅ Done (via inventory handler) |
| 10 | Low-stock alerts | ✅ Done (`inventory.stock.low` published via `checkAndPublishLowStock`) |
| 11 | Health-check alignment | ✅ Done |

### P2 - Nice to Have

| # | Task | Status |
|---|------|--------|
| 12 | Superset read-only DB user | ❌ Not started |
| 13 | Bulk item import endpoint | ✅ Done (`POST /inventory/items/import`, CSV upsert) |

## Remaining Gaps

1. **RBAC seed data**: default roles/permissions not yet seeded via migration or seed script (users JIT-provisioned but no role-permission rows)
2. **Recipe seed rows**: 39 menu-item → ingredient recipe mappings not seeded
3. **Integration tests**: reservation lifecycle tests not written
4. **Notifications-api subscriber**: `inventory.stock.low` event not confirmed consumed by notifications-api
5. **Pricing resolution endpoint**: `GET /items/{id}/price?quantity=N` not confirmed registered
6. **InventoryBalance.location_id**: FK not confirmed in schema

---

## Architecture Constraints for MVP

- **Single warehouse only** (Busia `MAIN`). Multi-warehouse routing is post-MVP.
- **Synchronous stock checks** from ordering-backend. Async event-driven decoupling is post-MVP.
- **Ent auto-migrate on startup** until Atlas migration files are generated and validated.
- **No UI** ships for inventory-api MVP. The inventory-ui is a separate deliverable with its own timeline.

---

## Dependencies

| Dependency | Version | Notes |
|------------|---------|-------|
| entgo.io/ent | v0.14.5 | ORM + code generation |
| shared-auth-client | v0.3.1 | JWT/JWKS + API key auth |
| httpware | v0.2.0 | HTTP middleware, health probes |
| shared-events | v0.2.0 | NATS JetStream helpers, outbox |
| pgx/v5 | latest | PostgreSQL driver |

---

## Risks

| Risk | Impact | Mitigation |
|------|--------|------------|
| SKU mismatch between ordering menu and inventory seed | Orders fail stock check | Cross-reference seed data with ordering-backend `MenuItems` before March 10 |
| Recipe/BOM not seeded in time | Ingredient-level tracking unavailable | Fallback: treat finished-good SKU as 1:1 with inventory item (no BOM explosion) |
| Atlas migration breaks existing data | Production downtime | Generate Atlas baseline from current schema, test on staging before cutover |

## Commerce and stock backlog (December 2026)

Source: [cash control and commerce backlog](https://github.com/Bengo-Hub/codevertex-private-docs/blob/main/shared-docs-internal/backlog/2026-12-cash-control-commerce-backlog.md) (private), raised from a client proposal in December 2026. Item numbers (C1, C2 ...) match that doc.

- [ ] C37: Interchangeable items: a substitute group or one-way alternative between items, owned here. POS shows the alternative and its stock; the sale deducts the item that actually left the shelf. Report substitutions per branch. Tenant setting, off by default.
- [x] C18: Reorder suggestions from sales velocity per outlet. `GET /inventory/reports/reorder-suggestions` (`internal/modules/reorder`) is scoped like the other stock reports, so branch staff see their own outlet. It reads the daily rate from the `item_consumption_daily` rollup in one grouped query. It suggests enough stock for the supplier lead time plus the cover days, less what is in stock and what is still due on sent or part-received purchase orders. A set reorder quantity is the smallest order. Items with no recent sales appear when at or below their reorder level. Results are most urgent first, capped at 500. Policy: tenant `settings.reorder` {lookback_days, lead_time_days, cover_days} on the inventory config, then the platform env `INVENTORY_REORDER_*`, then 30/7/14; query values override it for one look. inventory-ui page: Reports > Reorder Suggestions.
- [x] C18 follow-up: inventory-ui eb51d34 adds "Create purchase order" on Reorder Suggestions. With a location picked, it opens a new order for that location prefilled with the suggestions (at most 50), adding each item the normal way. The supplier is filled in when every suggestion names the same preferred supplier. The price guard and approvals still apply.
- [x] C18 one order per supplier (28 December 2026): the page has an "Order from" list with each preferred supplier and its number of items, and the button orders from one of them. Suggestions carry `unit` (the stock unit all their quantities are in) and `preferred_supplier_name`.
- [x] C18 units: the new order now converts the suggested quantity into the unit the item is bought in. 5,000 g of flour used to become an order line of 5,000 kg. Goods still due on sent orders are converted to the stock unit too, so 2 kg on order count as 2,000 g. When a unit cannot be converted, the line is ordered in the stock unit.
- [ ] C17: A lorry or van can be a selling outlet with its own stock location.
- [x] C21: WooCommerce importer. The CSV import recognises WooCommerce's own product export and maps SKU, name, description, regular price, category (deepest level), brand, stock, published, tags and weight. Variable, grouped and external parents are skipped and counted as `skipped`; variations import as items. Old image addresses are kept in item metadata `woo_image_urls` for a copy step.
- [x] C21 follow-up: the 301 map is live in ordering-frontend (26814fa). `POST /inventory/items/import/woo-images` queues a background job that copies every item's `woo_image_urls` into object storage while the old site is still up. The job:
  - runs with 3 at a time, fetching from public hosts only (netguard), at most 15 MB per image, with 2 retries on a 5xx or network error and no retry on a 4xx;
  - stores each image through the same rules as an upload;
  - applies the same plan limits: one image always, more only with the multiple-images feature, up to the per-item cap;
  - clears `woo_image_urls` and keeps the failures in `woo_image_urls_failed`.
- [x] C21 follow-up: inventory-ui 85b4955 adds a "Copy pictures" button on the catalog import result when the file was a WooCommerce export. Completion is reported through the bulk-job notice.
- [x] Approver signatures (2026-12-14, shared signature plan phase 3): approvals keep a fixed copy of the approver's auth-api signature in private object storage and the purchase order, requisition, purchase return, goods receipt, stock adjustment and stock count PDFs print it. See `docs/procurement-approvals.md`. The inventory-ui approve dialogs ask for the signature once when the user has none.
- [x] C14: Stock issue tagged with `project_id` for contract deliveries. POST /inventory/requisitions/{id}/issue issues an approved inventory requisition from a chosen warehouse, line by line, and completes it once every line is out. With a project on the requisition each line is a `project_issue` adjustment (needs a project and a negative quantity), whose stock.adjusted event carries `project_id`. Treasury books it to cost of sales on that project. Without a project the issue is `internal_consumption`.
- [x] Requisitions are met line by line (2026-12-28, `docs/requisitions.md`). Issuing again after a partial issue takes only the open lines, short stock is refused instead of going below zero, and two people at once issue or order once. Ordering by hand needs an approved requisition and also takes outside goods and services. A line without a supplier is no longer dropped when the others are ordered on approval. A request without prices is estimated at cost, so the approval limits work. Orders go to the branch the request names. inventory-ui has the Issue and Order buttons.
- [x] Fixed assets follow the person who holds them, and depreciation is right (2026-12-29, `docs/fixed-assets.md`). The holder is an employee of erp-api, picked by name; a transfer hands an asset over or takes it back. Rates are percent per year, one month per run, and asset events now reach the ledger.
- [ ] Treasury serves the KRA capital allowance classes and rates; today they are written into the inventory-ui asset form.
- [ ] Requisition form: pick the project from a list. Today staff type the project's id by hand.