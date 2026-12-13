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

### treasury-api, bill amounts at the cent (e21ef599)
- `decutil.RoundMoney` is the one decimal money rounding helper. It takes the decimal places from the shared `httpware/money` table, so the decimals in treasury round exactly as every service rounds floats. The ledger line rounding uses it too.
- Bill create and bill edit round each line's net and tax and total the rounded lines, so a bill, its journal and the supplier balance agree to the cent.
- Backfill 14 (2026-12-02, all tenants) rounded 267 bills, 993 bill lines, 134 payments, 1,659 AP statement rows and 16 supplier balances. Backups are `*_bk_round_20261202`. No bill moved by more than 0.05, fully paid bills stayed paid, and payments still match amount_paid.

### Recipe costs
- All 252 urban-loft recipes were recosted through `POST /recipes/recompute-costs` (2026-12-02).
- A platform-owner call with the slug in the path and `?tenantId=` recosted 0 recipes; the tenant UUID in the path works. Open bug: the slug path should honour `?tenantId=` for platform owners.

### Urban Loft item units and recipe lines (2026-12-02)
- Script 12 re-costed 11 items on their real unit and removed the phantom stock from g/ml receipts booked as kg/L:
  - sugar 6.02 to 140.26/kg and 1,030 to 31 kg;
  - red capsicum 69.79 to 297/kg and 3,396 to 21 kg;
  - also yellow capsicum, margarine, Jogoo, yoghurt, basmati, tomato sauce, cumin, peanuts and carrots.
- 9 item-only fixes: cucumber, Vanilla Syrup, five wines, sugar and carrot purchase prices, and the Pinacolada cost.
- Stock layer value -251,495; no GL entry was posted, because 03c already reversed those receipts.
- Script 13 changed Veggie Burrito carrots from 50 kg to 50 g a portion.
- The eight over-deducted items (chicken breast and the rest) already have correct recipe lines. The over-deduction ran from 7 Jul to 29 Sep, and the negative-stock resets absorbed it.
- All 252 recipes were recosted again; none costs more than 70% of its price.
- Scripts and report: `D:\tmp\ul_units_audit`.

### boi margins (2026-12-02)
- 3,662 past sale lines got `unit_cost_at_sale` from what inventory actually charged them (3,660 from consumption, 1 from a COGS journal, 1 from the catalog). Their profit no longer moves with buying prices.
- Coverage is now Aug 3,912/3,994, Sep 4,894/4,927, Oct 4,063/4,114 and Nov 4,430/4,518. The remainder is unfinished or voided orders and 7 zero-cost lines.
- August margin is 6.25% (it showed 8.42% because 212 items carried no catalog cost).
- pos-api: the till's `resolveLineCosts` now reads only the tenant-wide catalog row. An outlet availability row used to win and book COGS at 0.
- The Edit Sale stamp was already fixed in df17f29.

### Jose Cuervo tots and ice cream (2026-12-02)
- JOSE CUERVO 1L:
  - Every tot recipe pours 30 ml, so a 1 L bottle is 33.3333 tots.
  - Its three receipts were one bottle each but were booked as 33, 1 and 38 tots. The open layers are now 33.3333 tots each, and the item costs 92.00 a tot (was 156.41).
  - It is now bought by the bottle: 33.3333 tots at 3,100.
  - Script: `D:\tmp\jose\16_jose_cuervo_tots.sql`.
- Ice cream:
  - GRN-261111-000548 was 1 L, not 1,000 L. 999,000 ml of phantom stock came off (on hand is now 88,880 ml).
  - Every layer is costed at its receipt price, so the item is 0.3752/ml (was 0.0493), and the purchase price is 362.20 a litre.
  - Script: `D:\tmp\icecream\18_ice_cream_1l.sql`.
- 37 items carry `metadata.needs_review_20261202` with the question for the client (`D:\tmp\flag\17_flag_client_review.sql`). The WhatsApp draft is `D:\tmp\flag\whatsapp_urban_loft.txt`.
- The tot is now a tenant setting:
  - `settings.tot_ml` on the tenant inventory config (10 to 100 ml, validated on save) overrides the platform default `INVENTORY_DEFAULT_TOT_ML`, and that overrides the 30 ml built in (`tenantconfig.TotMLFor`).
  - `units.ConvertFor` treats a tot as that volume, so a "1 tot" recipe line on a spirit stocked in ml, L or 750 ml bottles deducts the real pour. It used to fall through as the same unit, deducting 1 ml or 1 bottle.
  - `stockcalc.ConvertToStockUnit` uses it for every stock and recipe conversion, read through the 30 s tenant config cache.
- Platform-owner calls with a tenant slug in the URL now reach that tenant:
  - TenantV2 runs before authentication on `/{tenant}`, so `ResolveTenantForRequest` now also takes the platform-owner flag from the token claims.
  - It honours `?tenantId=` and resolves a slug naming another tenant.
  - The owner's own slug still means all tenants.

### Bills paid without a payment record (2026-12-02)
- 221 bills were paid through the old PayBill code before treasury 919d40cb (23 Aug), which posted the cash journal but had nowhere to store amount_paid or a payment row.
- Every bill traced to its goods receipt and PO, and each total already equalled the purchase amount.
- Script 15 wrote the 215 payment rows and amount_paid (1,684,563.09), and re-posted two journals booked a cent over.
- Six of them were second bills of a goods receipt billed twice on 22 Jul (tenant 168a508a, 14,068). Script 19 voided them and reversed their bill and cash journals and supplier lines.
- treasury 3c91dbc0: a source is billed once even when two deliveries race. The earliest bill wins and a later one deletes itself before any line, journal or balance is written.
- urban-loft:
  - 74 supplier payments had been booked out of 1400 Accounts Receivable, picked in the July pay-bill dialog, or fell back to the bank account. Script 19 re-posted them out of the 1000-01 Cash drawer and re-pointed their account fields.
  - The current dialog lists only bank or cash accounts, so this can't recur.
- Result: both tenants' balance sheets foot to the cent, no journal is unbalanced, and no paid bill lacks a payment. Scripts are in `D:\tmp\paid_no_payment`.
- Script 20 voided the 16 remaining duplicate bill groups (later twin of each, all true twins).
  - 168a508a: 7 open twins (12,875) reversed, and one unposted draft cancelled. DHALIA, KHAYEGA MEAT, market and Khetias each owe less by what was owed twice.
  - urban-loft: 8 paid twins (21,583.62) and their cash journals reversed; supplier balances unchanged.
  - Tenant 68cfcb32: the 3 payment rows pointing at chart accounts 1400 and 1500 had their account fields cleared, because their journals credited the right accounts (1300 and 1000) through the method default.
  - Result: 0 duplicate groups remain, and all three tenants foot to the cent. Recipes were recosted once more (252).
- Script 21:
  - 39 purchases were billed by both the PO route and the goods receipt route (8 to 18 Jul, all true twins). The extra bill of each was voided, keeping the goods-receipt bill, or the posted PO bill where the goods-receipt bill was an unposted draft.
  - urban-loft's cash drawer got back 101,600.88 paid twice, and DHALIA owes 3,530 less.
  - 153 payment rows and 146 bills that held a chart account id in their account fields were cleared.
- treasury a7d5ba52:
  - `CreateBill` keeps one live route per purchase: the earliest of a PO bill and the goods-receipt bills decides, in either arrival order.
  - Cancelled bills no longer block a re-bill.
  - Unique index `vendorbill_source_billed_once` (migration 20261202120000).
  - `payref.CheckUnused`: a manual payment reference closes one payment only, across invoice payments and AR receipts.
- UL2404MCL8 (2 Dec):
  - One Urban Loft M-PESA payment was booked as a receipt and on two invoices, one of them Alpha China's, which renewed Alpha.
  - The Alpha use and the extra receipt were hard deleted, Alpha's invoice INV-261128-000040 is unpaid again, and its subscription is back to 5 Nov to 5 Dec. No live Alpha sessions existed.
  - Urban Loft keeps it once, on INV-261126-000039.
  - Scripts are in `D:\tmp\alpha`.
- Final check across all tenants: every balance sheet foots, no journal is unbalanced, and no duplicate bill or reused manual reference remains.

### Pay suppliers on receipt (2026-12-02)
Shops often pay the supplier in cash or by M-PESA when the goods arrive, then had to find the bill in treasury and pay it again by hand. A receipt can now record that payment, and treasury pays the bill it raises for the receipt.

- Setting (inventory settings bag), saved with `PUT /inventory/settings`. Since 13 December 2026 it is on by default for every tenant whose plan has `receipt_auto_settle`. A tenant can turn it off and a saved `false` is kept; a plan without the feature never settles, whatever is saved. Saving it on still needs the feature (`ReceiptAutoSettleSaved`), and the settlement accounts endpoint reports it on only when the plan allows it:
  ```json
  "receipt_settlement": {"auto_settle_on_receipt": true, "default_account_id": "<treasury bank account id>", "default_method": "cash"}
  ```
  - It lives in inventory because it decides what the receiving dialog offers. The account is a treasury `bank_accounts` id, and treasury checks it when paying, so treasury still owns the money side.
  - `ValidateSettings` refuses a non-boolean switch, an account that is not a UUID and an online method.
- Goods receipt dialog:
  - Setting off: a line suggests "Pay suppliers on receipt? Turn on auto-settle". Users with `inventory.settings.change` or `inventory.settings.manage` (owners pass) can turn it on from there.
  - Setting on: a "Settle now" section, ticked by default, with the account it was paid from (the tenant default, else the first cash account), the method (cash, M-PESA sent by hand, bank transfer, bank, cheque, card, other), and the reference.
  - The reference is required for M-PESA sent by hand, bank transfer, bank and cheque. Treasury refuses one already used (payref, 409 `DUPLICATE_PAYMENT_REFERENCE` on the manual pay endpoint).
  - Either tick the lines paid (untick a line not paid yet) or enter the amount paid, which is spread over the received lines by cost to the cent.
  - The section always shows what will be settled, from which account, and what stays open on the bill. Line amounts are at the order price with VAT added when charged on top, which is what the bill carries.
- inventory-api:
  - `goods_receipts.metadata` jsonb (migration 20261202120000) keeps the instruction on the draft as `settlement`, so it survives an approval before posting.
  - `goods_receipt.posted` gains `settlement`: `{account_id, method, reference, mode: "lines"|"amount", amount, lines: [{po_line_id, item_id, amount}]}`. In amount mode the lines are the prorated split, capped at the receipt total.
  - `GET /inventory/settlement-accounts`: treasury's active cash, bank and mobile money accounts (cash first) with the setting.
  - `GET /inventory/goods-receipts/{id}/bill`: the bill treasury raised for the receipt (number, status, paid, `settle_error`), read from treasury's by-source endpoint. The receipt drawer shows it.
- treasury-api:
  - `GoodsReceiptBillSubscriber` creates the bill as before. With `settlement` it pays through the existing auto-pay path (`autoPayBill` into `PayBill`), so the payment row, AP lines, cash or bank journal, supplier balance and approval gate are the same as a manual payment. A receipt's settlement wins over the supplier's own auto-pay, so one bill is never paid twice.
  - Lines mode pays the bill amount of the ticked lines; amount mode pays the amount. Every line ticked, or an amount that covers the bill, pays the bill in full.
  - A bill held by the over-PO guard is never paid; it gets `settle_error` saying why.
  - The account must be the tenant's active cash, bank or mobile money account.
  - `PayBill` now checks a manual reference with `payref.CheckUnused` for offline methods.
  - A payment that fails leaves the bill open with `settle_error` and `settle_error_at` in its metadata. The supplier's auto-pay failures are recorded the same way. Any later payment clears them.
  - Only a payment that lost a race on the bill is retried, three times with doubling backoff from 200 ms.
  - The by-source endpoint returns `settle_error`.
- Tests:
  - inventory-api `extras_grn_settlement_test.go`: proration adds up to the cent, line amounts with VAT, both payload modes, the amount cap, validation and the metadata round trip. `tenantconfig/receipt_settlement_test.go` covers the setting.
  - treasury-api `receipt_settlement_test.go`: the payment request for each mode. `goods_receipt_settlement_db_test.go` runs the subscriber on the local database: full and partial payments, a held bill not paid, and a reused M-PESA code leaving the bill open.
  - inventory-ui `node-tests/receipt-settlement.test.ts`: proration and the preview.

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
- 221 bills (1.70M in total, mostly August) are marked paid but have no amount_paid or payment rows. This predates the repair; it needs a decision on how they were paid.
- The cloned BOMs are closed: the client's printed menu and the confirmation are final.
- Inventory 1500 (1.26M) against stock valuation: reconcile after the client answers the items below, then post one adjusting entry.
- Recipe costs need one more recalculation for the ice cream and Jose Cuervo fixes. The platform token expired before it ran; press "Recalculate all recipe costs" on Recipes, Health for urban-loft.
- Still need the client:
  - KICK OFF COMBO: 2 kg chicken a portion?
  - Seven items with costs 2x to 8x off.
  - 29 zero-cost goods.
  - 6 write-offs with no purchases.
  - 5 unclear quantities (mozzarella, Blue Curacao, chicken burger, apples).
- The cheese and capsicum PO lines still read as fully received. The 41 PO-level bills with no goods receipt link were not compared.
- 30 sellable goods and the Camino Blanco bottle still have no cost. These are filled from their latest lots during the repair.
- Pay on receipt:
  - The ent code for `goods_receipts.metadata` was written by hand to match the generator. Run `go generate ./internal/ent` once and check it gives no diff.
  - Treasury's bills page does not show `settle_error` yet; it is in the bill's metadata.
  - Done: the inventory settings page has a "Pay suppliers on receipt" card (switch, default account and method), and it shows the switch on by default.
