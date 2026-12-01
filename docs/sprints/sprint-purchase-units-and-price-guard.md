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

### treasury-api, ledger rounding (bc0a0dd3)
- The urban-loft balance sheet was out by 0.01 (Assets 8,893,837.14 against 8,893,837.13). Ledger lines held sub-cent amounts, and the report rounds each account before totalling.
- `ledger.roundLinesToMinorUnit` now rounds every new journal line in `createDraftEntry` to its currency's minor unit, taking the decimal places from the shared `httpware/money` table. It puts the residual on the largest line of the short side, so the entry still balances to the cent. Foreign-currency entries are left as they are.
- A backfill (script 11) rounded the 7,524 existing sub-cent lines in 6 tenants the same way. The largest single move was 0.005. The backup is `ledger_transactions_bk_round_20261201`.

## Shipped
- inventory-api 38c6b55 (deployed 2026-12-01, the settings migration is live), 0d627b2; treasury-api bbc51ba5, bc0a0dd3; pos-api 40b877b6; inventory-ui 35105a1.

## Data repair
- **Urban Loft menu (done 2026-12-01):** prices, renames and the new items from the printed menus and the client's confirmation, with backups `*_bk_ul_menu_20261201`.
- **Bills, payments and adjustments (done 2026-12-01, after the deploy):** 17 SQL steps through kubectl. Each step ran as a dry run first and then for real, with backup tables `*_bk_ul_20261201*`. The scripts and run logs are kept in `D:\tmp\urbanloft_repair_20261201`.
  - 12 open inflated bills: 58,532,920 down to 147,364. 7 paid inflated bills: 3,915,500 down to 40,724, with the 3,895,417 excess put back into the cash drawer account.
  - 9 under-billed bills raised by 4,341.82. The 9 phantom receipt bills were voided and their stock taken back out (998 kg of cheese slice, 1,016 kg of red capsicum, 2 kg of yellow capsicum).
  - The July duplicate BILL-000001 was voided. Cumin on PO-578 was set to 100 g (the phantom 99,900 g came off stock). The PO-584 peanuts were set to the 275 g pack price.
  - 143 unit-error adjustments and 14 judged ones were rescaled, revalued or voided at the source.
  - The manual revaluation journals 005799 to 005801 (26 Sep) corrected the same adjustments by hand, so they were reversed rather than counted twice.
  - Result: the trial balance foots, every journal balances, every bill's paid amount matches its payments, and Inventory 1500 is 1,264,896 against a stock value of 0.6M to 3.2M.

## Open
- Vendor bill and other document amounts can still carry sub-cent fractions (for example a bill total of 1,112.003455). Their journals now post at cents. Rounding the documents themselves at the source with money.Round2 is a follow-up.
- Recipe costs: press "Recalculate all recipe costs" on Recipes, Health for urban-loft. I didn't call the endpoint, because it needs a signed-in user.
- Inventory 1500 (1.26M) is still between the lot value (0.63M) and on-hand × item cost (3.2M). Some item costs and lots are still scaled to the wrong unit (sugar at 6.02 per g, for example), so a final adjusting entry waits until those are cleaned up.
- 19 adjustments need the client's answer. 8 are negative-stock resets that point to recipe quantities in g read as kg. 6 are write-offs with no purchases on record. 5 are unclear quantities (mozzarella, Blue Curacao, chicken burger, apples). The list is in audit.md, next to the scripts.
- The cheese and capsicum PO lines still read as fully received. The 41 PO-level bills with no goods receipt link were not compared.
- The kitchen and bar have to confirm the BOMs cloned for the new menu items.
- 30 sellable goods and the Camino Blanco bottle still have no cost. These are filled from their latest lots during the repair.
