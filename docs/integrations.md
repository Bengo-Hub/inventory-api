# Inventory Service - Integration Guide

## Overview

This document provides detailed integration information for all external services and systems integrated with the Inventory service, including internal Codevertex microservices and external third-party services.

---

## Table of Contents

1. [Internal Codevertex Service Integrations](#internal-codevertex-service-integrations)
2. [External Third-Party Integrations](#external-third-party-integrations)
3. [Integration Patterns](#integration-patterns)
4. [Two-Tier Configuration Management](#two-tier-configuration-management)
5. [Event-Driven Architecture](#event-driven-architecture)
6. [Integration Security](#integration-security)
7. [Error Handling & Resilience](#error-handling--resilience)

---

## Internal Codevertex Service Integrations

### Auth Service

**Integration Type**: OAuth2/OIDC + Events + REST

**Use Cases**:
- User authentication and authorization
- JWT token validation
- User identity synchronization
- Tenant/outlet discovery

**Architecture**:
- Uses `shared/auth-client` v0.1.0 library for JWT validation
- All protected `/v1/{tenant}` routes require valid Bearer tokens

**Events Consumed**:
- `auth.tenant.created` - Initialize tenant in inventory system
- `auth.tenant.updated` - Update tenant metadata. A rename (same UUID, new slug) moves the local `tenants` row onto the new slug and drops the cached `tenant:{slug}` entry under both the old and new slug; `SyncTenant` writes the slug on its update path as well
- `auth.tenant.synced` - Sync tenant metadata
- `auth.outlet.created` - Create outlet reference
- `auth.outlet.updated` - Update outlet metadata
- `auth.user.signature_updated` - A user saved, replaced or deleted their signature: I drop the cached lookup in the auth-client `SignatureClient`

**An outlet's own brand (28 December 2026)**: an outlet can have its own logo, colours, name and contacts in auth-api (`metadata.brand`). `documents.Service.GetBranding` takes the outlet and lays them over the tenant's (shared `cache` `GetDetailsForOutlet`). A document about a warehouse carries that warehouse's outlet, whoever prints it; a report, barcode sheet or ticket carries the outlet being looked at. The address, tagline and KRA PIN stay the tenant's.

**Saved signatures**: approvals read the approver's signature from auth-api (`GET /api/v1/s2s/users/{id}/signature`, `INTERNAL_SERVICE_KEY`) through auth-client v0.21.0 and keep a fixed copy in inventory's private object storage. Details in `docs/procurement-approvals.md`, "Approver signatures".

### Ordering-Backend

**Integration Type**: REST API + Events (NATS)

**Use Cases**:
- Menu availability queries
- Stock reservation for orders
- Order consumption events
- Recipe/BOM explosion

**REST API Usage**:
- `GET /v1/{tenant}/inventory/items/{sku}` - Get stock availability
- `POST /v1/{tenant}/inventory/reservations` - Reserve stock for order
- `POST /v1/{tenant}/inventory/reservations/{id}/release` - Give a hold back (safe to repeat; 404 for an unknown hold, 409 once its goods have left)
- `POST /v1/{tenant}/inventory/consumption` - Deduct the goods of an order that never reached a till

**One online order, one deduction** (2026-12-28): the hold only keeps the goods from being sold twice. When the order has a copy at the till, the till's sale (`pos.sale.finalized`) takes the goods and ordering-backend releases the hold. Without a till, ordering-backend sends the sold items to `/consumption` and then releases the hold. It no longer calls `/reservations/{id}/consume`.

**Events Consumed**: `ordering.order.payment_confirmed` (event tickets only). Holds are released by the REST call above, not by an event.

(The `ordering.return.approved` consumer was removed on 2026-10-02: ordering-backend never
publishes that subject. Add a consumer again only when ordering ships returns.)

**Events Published** (✅ via outbox pattern):
- `inventory.stock.updated` - Stock level changed
- `inventory.stock.low` - Low stock alert (via `checkAndPublishLowStock`)
- `inventory.stock.out` - Item goes to zero
- `inventory.reservation.confirmed` - Reservation created
- `inventory.reservation.released` - Reservation released
- `inventory.stock.consumed` - Consumption recorded
- `inventory.purchase_return.created` / `inventory.purchase_return.approved` - Goods returned to a supplier. `approved` makes treasury raise the vendor credit note and the eTIMS return-to-supplier movement (stockIO 12), so it is published only for `destination=supplier`.
- `inventory.service_order.created` / `.sent` / `.returned` - Goods sent for repair (a purchase return with `destination=service`), approved and sent out, and received back from the provider. These events carry no credit; treasury has no subscriber for them on purpose. The stock movements behind them use the adjustment reasons `service_out` and `service_in`, which treasury's eTIMS `stock.updated` handler skips and which are never GL-posted. Units that cannot be repaired are written off through a normal `damaged` adjustment, which is the only part that reaches the books.

### POS Service

**Integration Type**: REST API + Events (NATS)

**Use Cases**:
- Catalog sync: pos-api projects `catalog_items` from inventory-api item master
- Stock consumption backflush: on sale completion, pos-api calls consumption endpoint
- Recipe BOM explosion: for restaurant/bar items, inventory-api expands recipes on consumption
- Stock level visibility: real-time stock shown at checkout (retail mode)
- Low-stock alerts: inventory-api notifies pos-api when stock falls below reorder level

**REST API Usage**:
- `GET /v1/{tenant}/inventory/items` — Catalog sync; pos-api projects into `catalog_items` table
- `GET /v1/{tenant}/inventory/items/{sku}` — Single item lookup (stock check at checkout)
- `POST /v1/{tenant}/inventory/consumption` — Record sales consumption on order completion
  - Payload: `{ pos_order_id, outlet_id, items: [{ sku, quantity, uom_code }], idempotency_key }`
  - Idempotency key is `pos_order_id` — safe to retry
  - For recipe items, inventory-api performs BOM explosion internally (e.g., a "Grilled Chicken" dish consumes chicken, oil, spices from ingredient stock)
- `GET /v1/{tenant}/inventory/availability` — Batch stock check (used at cart addition in retail mode)

**Modifier groups and their kinds (30 December 2026)**:
- Every group carries `kind` (`preparation`, `accompaniment`, `choice`, `extra`, `removal`), `kind_label` (its name for this company, "Cooking style"), `line_label` (the words in front of the chosen options, "With") and `display_order`. `kind_chosen` is false when the kind was read from the group's name.
- pos-api and ordering-backend copy `kind` and `line_label` onto the order line when it is sold, so tills, dockets, receipts and the online menu show a dish the same way.
- `GET /{tenant}/inventory/modifier-setup` returns the kinds with the company's wording and the ready-made groups. `PUT` (permission `inventory.variants.change`) saves the company's own.
- `POST /{tenant}/inventory/modifier-groups/attach` (permission `inventory.variants.add`) adds one group to up to 200 items: `{item_ids: [...], group: {name, kind, is_required, min_selections, max_selections, options: [...]}}`. It answers `{added, skipped}`. An item that already has a group of that name is skipped, so sending it twice changes nothing.
- A sale line sends its chosen options with `inventory_modifier_option_id`. The amount taken is the option's own. How each kind moves stock: `docs/recipes.md`.

**Item Compliance Flags (read by pos-api at catalog sync)**:
- `requires_age_verification` → pos-api shows age-check prompt at line addition (pharmacy, alcohol)
- `is_controlled_substance` → pos-api enforces pharmacist witness flow
- `track_serial_numbers` → pos-api captures serial numbers at checkout (Sprint 7 retail)
- `track_lots` → pos-api records lot/expiry at checkout (pharmacy Sprint 8)
- `is_perishable` → FIFO lot selection enforced by inventory-api on consumption

**Events Consumed** (✅ wired):
- `pos.sale.finalized` — BOM backflush; inventory-api performs recipe explosion and decrements `InventoryBalance.on_hand`
- `pos.return.completed`, `pos.exchange.completed`, `pos.return.restock_requested`: restock a
  completed customer return through `stock.RestockReturn`. SKUs the sale consumed are reversed with
  `ReverseConsumption`, so the goods go back to the warehouse the sale drew them from, recipe items
  return ingredient by ingredient, and the reversal cap stops a return and an Edit-Sale reversal on
  the same order from putting the same stock back twice. SKUs with no recorded consumption are
  restocked directly into the outlet's warehouse with ledger rows. Idempotency key
  `pos-return-<id>` (or `pos-exchange-<id>`) whichever subject delivered it. Tenant comes from the
  shared-events envelope (`DecodeEvent`); gated by `basic_inventory_access` like the sale consumer.
  The outcome (status plus per-SKU warehouse) is published as `inventory.return.restocked`.
  Stock history labels these rows "Customer Return".
- Buyer identity on both: a CRM-linked buyer arrives as `crm_contact_id` only (no `customer_name` or
  `customer_phone`). Inventory stores just the id on the consumption line and reads the name from
  marketflow-api (`POST /api/v1/internal/contacts/batch`, one call per ledger page) when the stock
  history is shown; "Customer" when the CRM cannot name it, "Walk-in" when there was no buyer.
- `POST /v1/{tenant}/inventory/consumption/reverse` (S2S, 2026-07-17) — BOM-accurate consumption
  reversal for pos-api's txn-reversal tool: returns the actually-deducted quantities (net of
  recorded shortfall/theoretical/unit-mismatch) to the balance, writes negative compensating
  consumption lines + daily-rollup decrements, capped against prior reversals, idempotent on
  `idempotency_key`. Emits `stock.consumption_reversed`.
  Optional `kind` (2026-11-03) says why the stock came back: `void` (Delete Sale), `edit` (Edit
  Sale reduction), `return` (customer return or exchange) or `reversal` (anything else). The kind
  and reason are stored on the compensating `consumptions` row's `metadata`. Without a kind it is
  inferred from the idempotency key (`pos-shred-` is a void, `pos-return-`/`pos-exchange-` a
  return) and then from the reason text pos-api writes ("Delete Sale", "Edit Sale").

**Stock history and undone sales (2026-11-03).** `GET /{tenant}/inventory/items/{sku}/stock-history`
shows a void as a "Sale Voided" row (type `sale_reversal`; edits read "Sale Edited", other undos
"Sale Reversal"), and marks the original Sold row with `status` (`voided`, `partially_returned`
and so on) plus `reversed_quantity`, so a voided receipt number never reads as a standing sale.
The reversals are read for the sold orders regardless of the date window, so a sale in range
still shows as voided when the void came later. `total_sold` is net of voids, edits and
reversals, reported separately as `total_sale_reversals`; only customer returns count in
`total_sell_returns`. Exports print the same status, e.g. "Sold (Voided)". Reversals written
before 2026-11-03 through pos-api's reversal engine (fiscalised Delete Sale, Edit Sale) carry no
stored kind and still read "Sale Reversal"; Delete Sale on a non-fiscalised sale is recognised
from its `pos-shred-` key, so BOI's 005924 shows as voided.

**Events Published** (inventory-api → pos-api subscribes):
- `inventory.catalog.updated` — pos-api refreshes `catalog_items` projection (❌ pos-api NATS subscriber not yet wired — Sprint 6 gap)
- `inventory.stock.low` — pos-api creates stock alert notification (❌ pos-api subscriber not yet wired — Sprint 6 gap)
- `inventory.stock.out` / `inventory.stock.in`: pos-api and ordering-backend change catalog override availability only when the payload has `affects_availability: true` (tenants with `auto_hide_on_stock_out` on). By default it's an alert only and availability stays manual.

**Auth**: S2S via `X-API-Key: {INTERNAL_SERVICE_KEY}` header  
**Env vars (pos-api)**: `INVENTORY_SERVICE_URL=https://inventoryapi.codevertexafrica.com`, `INTERNAL_SERVICE_KEY`

Only an internal service or a platform key skips RBAC and outlet limits (`claims.TrustedService()`,
auth-client v0.22.1). A tenant's own App key is a service caller too, but it is checked like a user and
held to its outlet, and the auth middleware (`WithService("inventory")`) refuses it without an
`inventory:` scope. Before 24 December 2026 any App key skipped them.

### Logistics Service

**Integration Type**: REST API + Events (NATS)

**Use Cases**:
- Transfer task creation
- Pick-pack confirmation
- Zone/branch availability queries
- Dispatch preferences

**REST API Usage**:
- `GET /v1/{tenant}/inventory/availability?zone={zone}&branch={branch}` - Zone/branch availability
- `GET /v1/{tenant}/policies/dispatch-preferences` - Dispatch preferences
- `POST /v1/{tenant}/inventory/transfers` - Create transfer order

**Events Consumed**:
- `logistics.transfer.shipped` - Mark transfer as shipped
- `logistics.transfer.delivered` - Mark transfer as received

**Events Published**:
- `inventory.transfer.created` - Transfer order created
- `inventory.transfer.completed` - Transfer completed

### Treasury App

**Integration Type**: REST API + Events (NATS)

**Use Cases**:
- Cost accounting
- Invoice matching
- Subscription entitlement enforcement
- GL account mapping

**REST API Usage**:
- `POST /api/v1/{tenant}/expenses` - Export inventory costs
- `GET /api/v1/{tenant}/invoices` - Match supplier invoices
- `GET /api/v1/{tenant}/subscriptions/{id}/entitlements` - Check feature access

**Events Consumed**:
- `treasury.invoice.received` - Match supplier invoice
- `treasury.subscription.updated` - Update entitlements
- `treasury.tax.code_updated` - Drop the cached tax codes and VAT status for the tenant
- `treasury.tax.vat_status_changed` - The tenant started or stopped charging VAT: automatic item tax codes move between band D (Non-VAT) and band B (VAT 16%) in a background job. See [catalog-tax-codes.md](catalog-tax-codes.md).

**REST API Usage (tax)**:
- `GET /api/v1/s2s/{tenant}/taxes` - Tax codes with their KRA band (`kra_code`), resolved by band, never by spelling
- `GET /api/v1/s2s/{tenant}/tax-profile` - `vat_active`

**Item search for invoices (`GET /{tenant}/inventory/items?outlet_id=...&outlet_strict=1`)**:

Treasury's invoice line search sends the outlet picked in the header with `outlet_strict=1` and
`not_for_sale=exclude`, so a cashier at one branch sees only what that branch sells. With "All
Outlets" it searches the whole tenant. The strict outlet catalog keeps:

- goods, ingredients and equipment with an active balance in the outlet's own warehouses (a
  shared central store only counts for an outlet that has no warehouse of its own);
- recipes with at least one ingredient stocked there;
- services and vouchers in a category relevant to the outlet's use case.

Recipes, services and vouchers must also carry an item use case the outlet sells. The map lives in
`internal/modules/items/use_case_scope.go` and copies `itemUseCases` in inventory-ui's
`use-case-nomenclature.ts`: retail and manufacturing sell `RETAIL`; hospitality sells
`FOOD_BEVERAGE`, the hotel use cases, `CONFERENCE`, `AMENITY` and `RETAIL`; quick service sells
`FOOD_BEVERAGE` and `RETAIL`; pharmacy sells `PHARMACY`; services outlets sell the service trades
and `AMENITY`; a warehouse holds `RETAIL`, `FOOD_BEVERAGE` and `PHARMACY`. `PROFESSIONAL_SERVICE`
(delivery charges, consultations, fees) is allowed at every outlet. An outlet whose use case is not
in the map (HQ, general, wholesale, hospital) is not narrowed. The eTIMS item master in treasury
asks without `not_for_sale=exclude`, so ingredients and recipes stay registrable.

**Events Published**:
- `inventory.cost.allocated` - Cost allocation event
- `inventory.usage.metered` - Usage tracking for billing
- `inventory.asset.created`, `inventory.asset.updated`, `inventory.asset.depreciation_due`, `inventory.asset.disposed` - fixed assets for the ledger; every payload names its `tenant_id` (`docs/fixed-assets.md`)

### ERP Service (HR)

**Integration Type**: REST API, service to service (`X-API-Key: INTERNAL_SERVICE_KEY`, `X-Tenant-ID`)

- Out: `GET {ERP_SERVICE_URL}/api/v1/hrm/employees/lookup?q=|ids=` for the holder of a fixed asset, only when the plan has `hr_management`. Names are never stored here.
- In: erp-api reads `GET /v1/{tenant}/inventory/assets?custodian_id=&in_use=true` for the employee page, the exit clearance list and My Dashboard.

See `docs/fixed-assets.md`.

### Notifications Service

**Integration Type**: Events (NATS) + REST API

**Use Cases**:
- Low stock alerts
- PO approval notifications
- Expiry warnings
- Cycle count assignments

**REST API Usage**:
- `POST /v1/{tenantId}/notifications/messages` - Send notification

**Events Published**:
- `inventory.stock.low` - Low stock alert
- `inventory.po.approved` - PO approval notification
- `inventory.expiry.warning` - Expiry warning
- `inventory.cycle_count.assigned` - Cycle count assignment

### IoT Service

**Integration Type**: Events (NATS) + REST API

**Use Cases**:
- Temperature sensor data
- Humidity monitoring
- Compliance alerts

**Events Consumed**:
- `iot.temperature.reading` - Temperature reading
- `iot.humidity.reading` - Humidity reading

**Events Published**:
- `inventory.temperature.alert` - Temperature threshold breach
- `inventory.compliance.hold` - Compliance hold triggered

---

## External Third-Party Integrations

### Supplier APIs

**Purpose**: Automated PO submission, ASN ingestion

**Configuration** (Tier 1):
- API credentials: Stored encrypted at rest
- Endpoint URLs: Stored encrypted

**Use Cases**:
- Automated PO submission
- ASN (Advanced Shipping Notice) ingestion
- Supplier catalog sync

### Ecommerce Platforms (Future)

**Purpose**: Storefront inventory updates, order reservations

**Configuration** (Tier 1):
- Platform API keys: Stored encrypted
- Webhook secrets: Stored encrypted

**Use Cases**:
- Shopify integration
- Amazon integration
- Catalog sync
- Order reservations

### WMS/ERP Systems (Future)

**Purpose**: Third-party WMS/ERP connectors

**Configuration** (Tier 1):
- System credentials: Stored encrypted
- Integration endpoints: Stored encrypted

**Use Cases**:
- Data synchronization
- Order fulfillment
- Inventory reconciliation

---

## Integration Patterns

### 1. REST API Pattern (Synchronous)

**Use Case**: Immediate stock queries, reservation requests

**Implementation**:
- HTTP client with retry logic
- Circuit breaker pattern
- Request timeout (5 seconds default)
- Idempotency keys for mutations

### 2. Event-Driven Pattern (Asynchronous)

**Use Case**: Stock adjustments, PO status, consumption events

**Transport**: NATS JetStream

**Flow**:
1. Service publishes event to NATS
2. Subscriber services consume event
3. Process event and update local state
4. Publish response events if needed

**Reliability**:
- At-least-once delivery
- Event deduplication via event_id
- Retry on failure
- Dead letter queue for failed events

### 3. Webhook Pattern (Callbacks)

**Use Case**: External provider callbacks, supplier ASN

**Implementation**:
- Webhook endpoints in inventory service
- Signature verification (HMAC-SHA256)
- Retry logic for failed deliveries
- Idempotency handling

### 4. Streaming Pattern (Real-Time)

**Use Case**: Real-time stock updates to POS kiosks

**Implementation**:
- Server-Sent Events (SSE) for stock feeds
- WebSocket for bidirectional communication
- Automatic reconnection on failure

---

## Two-Tier Configuration Management

### Tier 1: Developer/Superuser Configuration

**Visibility**: Only developers and superusers

**Configuration Items**:
- Supplier API credentials
- Ecommerce platform API keys
- WMS/ERP integration credentials
- Database credentials
- Encryption keys

**Storage**:
- Encrypted at rest in database (AES-256-GCM)
- K8s secrets for runtime
- Vault for production secrets

### Tier 2: Business User Configuration

**Visibility**: Normal system users (tenant admins)

**Configuration Items**:
- Replenishment rules
- Dispatch preferences
- Warehouse settings
- Notification preferences

**Storage**:
- Plain text in database (non-sensitive)
- Tenant-specific configuration tables

---

## Event-Driven Architecture

### Event Catalog

#### Outbound Events (Published by Inventory Service)

**inventory.stock.updated**
```json
{
  "event_id": "uuid",
  "event_type": "inventory.stock.updated",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "item_id": "item-uuid",
    "warehouse_id": "warehouse-uuid",
    "on_hand": 100,
    "available": 95,
    "reserved": 5
  }
}
```

**inventory.transfer.created**
```json
{
  "event_id": "uuid",
  "event_type": "inventory.transfer.created",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "transfer_id": "transfer-uuid",
    "from_warehouse_id": "warehouse-uuid",
    "to_warehouse_id": "warehouse-uuid",
    "items": [...]
  }
}
```

#### Inbound Events (Consumed by Inventory Service)

**cafe.order.placed**
```json
{
  "event_id": "uuid",
  "event_type": "cafe.order.placed",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "order_id": "order-uuid",
    "items": [...]
  }
}
```

---

## Integration Security

### Authentication

**JWT Tokens**:
- Validated via `shared/auth-client` library
- JWKS from auth-service
- Token claims include tenant_id for scoping

**API Keys** (Service-to-Service):
- Stored in K8s secrets
- Rotated quarterly

### Authorization

**Tenant Isolation**:
- All requests scoped by tenant_id
- Provider credentials isolated per tenant
- Data isolation enforced at database level

### Secrets Management

**Encryption**:
- Secrets encrypted at rest (AES-256-GCM)
- Decrypted only when used
- Key rotation every 90 days

### Webhook Security

**Signature Verification**:
- HMAC-SHA256 signatures
- Secret shared via K8s secret
- Timestamp validation (5-minute window)
- Nonce validation (prevent replay attacks)

---

## Error Handling & Resilience

### Retry Policies

**Exponential Backoff**:
- Initial delay: 1 second
- Max delay: 30 seconds
- Max retries: 3

### Circuit Breaker

**Implementation**:
- Opens after 5 consecutive failures
- Half-open after 60 seconds
- Closes on successful request

### Monitoring

**Metrics**:
- API call latency (p50, p95, p99)
- API call success/failure rates
- Event publishing success rates
- Stock query performance

**Alerts**:
- High failure rate (>5%)
- Service unavailability
- Event delivery failures
- Low stock thresholds

---

## References

- [Auth Service Integration](../auth-service/auth-service/docs/integrations.md)
- [Ordering-Backend Integration](../../../ordering-service/ordering-backend/docs/integrations.md)
- [Logistics Service Integration](../logistics-service/logistics-api/docs/integrations.md)
- [Treasury App Integration](../finance-service/treasury-api/docs/integrations.md)

