# Sprint: purchase units, supplier bills and the price guard (2026-12-01)

## Why
Urban Loft's supplier payables were inflated by tens of millions of shillings, and its COGS and stock values didn't make sense. Its notebook showed 4.9M for one supplier and 53.5M for another, against real orders worth a few thousand shillings each.

The orders and goods receipts were right. The bills were not:
- A receipt line ordered in kg (or L) is converted to the stock unit (g or ml) before it touches stock.
- The `goods_receipt.posted` event then billed that converted quantity at the per-kg price.
- 4 kg of rice at 108 became a bill of 432,000 instead of 432.

Data entry made it worse in places:
- 100 kg of cumin was entered when 100 g was meant.
- A pack price of peanuts was typed as a price per gram.

BOI Enterprises also reported margins moving on old sales after a purchase at a new buying price.

## What I changed

### inventory-api
- **Supplier bill units.** The `goods_receipt.posted` lines are now in the PO line's unit: `quantity_received` × the PO `unit_price`, with `line_total`.
  - Each line also carries `po_line_id`, `po_line_total`, `stock_quantity` and `stock_unit_cost`, so treasury can cross-check it.
  - The rejected-goods return falls back to a price per stock unit, matching its stock-unit quantity.
  - An order with the same item on two lines at different prices bills each line at its own price.
- **One cost rule.** Recipe costing and the procure-to-order buying cost now read `stock.ItemCostPerStockUnit`, the same rule valuation and consumption use. A per-kg cost left on a gram item can no longer cost a recipe 1000× too high.
- **Purchase price guard** (`internal/http/handlers/extras_purchase_price_guard.go`) on PO create, PO amend and goods receipt create:
  - Refused with 422 `PRICE_GUARD_REFUSED`:
    - a quantity of zero or less, or a negative price;
    - an unknown item or unit;
    - an order unit that can't be turned into the stock unit when either one is a measure (kg against pcs);
    - a price per stock unit 20× or more away from the current cost.
  - Confirmation, 409 `PRICE_GUARD_CONFIRM`: a price 3× or more away, or a unit price that equals quantity × current cost (a line total typed as the unit price). The UI resends with `confirm_price_deviation: true` and a `price_deviation_reason`, which I keep on the order's notes.
  - The response lists each line with the current and entered cost per stock unit, the stock unit, the order unit and how many stock units one order unit holds.
- **Tenant settings bag.** `tenant_inventory_configs.settings` (jsonb, migration `20261201120000`) holds tunables that need no column of their own.
  - The guard reads `price_guard.warn_factor` and `price_guard.block_factor`, then the platform env (`INVENTORY_PRICE_GUARD_WARN_FACTOR`, `INVENTORY_PRICE_GUARD_BLOCK_FACTOR`), then the defaults of 3 and 20.
  - `PUT /inventory/settings` merges `settings` keys (a null removes one) and refuses malformed guard values.
- **Recost on manual cost edits.** The menu-item composite update recosts every recipe using an edited ingredient. The item update now also recosts when purchase price, pack size or yield change, not only cost_price. Both run detached with bounded retries and backoff (`recipes.RecostAfterCommit`).

### treasury-api
- `arpa/goods_receipt_bill_subscriber.go` compares each line with its `po_line_total`. When a line bills more than `TREASURY_BILL_OVER_PO_FACTOR` times its PO line total (default 10):
  - the bill is still created, so nothing is lost;
  - the bill carries `amount_check: over_po` and a reason in its metadata;
  - it is never auto-paid, and the event is logged as an error.

### pos-api
- `computeOrderProfit` (order detail, sales list, All Sales export) now uses `LineProfit`, which prefers the cost booked at sale. A purchase at a new price no longer changes the profit of sales already made, and the sales list agrees with the profitability reports.

### inventory-ui
- The goods receipt dialog shows each line's order unit and how many stock units it holds (`stock_unit`, `stock_units_per_unit` on the PO line detail). The cost and margin preview converts the received quantity and cost to the stock unit before it blends with stock on hand (`lib/receipt-cost.ts`, tests in `node-tests/receipt-cost.test.ts`).
- The PO page and the receipt dialog open `PriceGuardDialog` on a 422 or 409 answer. A refusal lists the lines to fix. A confirmation asks for a reason and resends.
- A new PO line no longer copies a price quoted in another unit when it can't convert it. The price is left blank, and a purchase unit missing from the tenant's units list raises a warning.

## Shipped
- inventory-api 38c6b55 (deployed 2026-12-01, the settings migration is live), treasury-api bbc51ba5, pos-api 40b877b6.

## Data repair
- **Urban Loft menu (done 2026-12-01):** prices, renames and the new items from the printed menus and the client's confirmation, with backups `*_bk_ul_menu_20261201`.
- **Bills, payments and adjustments:** fixed with kubectl and raw SQL once this code is deployed (backup tables, dry run, one transaction, verify). Progress is tracked in the session plan.

## Open
- Urban Loft bills, payments, Mosses credits, adjustments and phantom receipts: the scripts are drafted and checked read-only, but not yet run.
- The kitchen and bar have to confirm the BOMs cloned for the new menu items.
- 30 sellable goods and the Camino Blanco bottle still have no cost. These are filled from their latest lots during the repair.
