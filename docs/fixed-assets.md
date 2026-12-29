# Fixed assets: who holds them and how they lose value

Inventory owns the asset register (`assets`, `asset_categories`, `asset_transfers`, `asset_maintenances`,
`asset_disposals`, `asset_insurances`, `asset_reservations`, `asset_audits`). Treasury owns the ledger side
(cost, depreciation journal, capital allowances) and follows the `inventory.asset.*` events. Code:
`internal/http/handlers/extras_assets.go`, `extras_asset_ops.go`, `asset_custody.go`. Screens: inventory-ui
under Assets and Asset categories. Plan feature: `fixed_assets`. Permissions: `inventory.assets.*`.

## Who holds an asset (2026-12-29)

- The holder is `custodian_id`, the id of an employee in erp-api. The register keeps the id only; names are
  read live, so a renamed or departed person shows correctly without a copy.
- `GET /{tenant}/inventory/lookups/employees?q=|ids=` serves the picker and the names of a list
  (`inventory.assets.view`). It asks erp-api service to service and answers `available: false` when the plan
  has no `hr_management`; the screens then leave the holder out.
- The holder is chosen when the asset is registered. After that a transfer changes it, so every change of
  hands is on record and follows the approval rules. An edit that names another holder answers
  409 `USE_TRANSFER`.
- In a transfer, `to_user` left out keeps the holder, an employee id hands the asset over, and `null` takes it
  back into the store. The transfer records who had it before. The transfer and the asset change in one
  transaction.
- `GET /{tenant}/inventory/assets?custodian_id=&in_use=true` lists what one person holds, without disposed and
  retired assets. erp-api reads it for the employee page, the exit clearance and My Dashboard.

## Depreciation

- `depreciation_rate` is a percentage **per year**, on the asset and on the category. 0 or empty is no
  depreciation (land).
- Each run takes one month: a twelfth of the yearly rate on cost less salvage value (`straight_line`) or on the
  book value (`declining_balance`), in whole cents and never below the salvage value. A month is applied once
  per asset, also when the button and the scheduler meet.
- The register and the event `inventory.asset.depreciation_due` are written in one transaction. The event
  carries the `amount`, the `period` and the opening balances. An asset without a rate answers 409 `NO_RATE`.
- The scheduler is off unless `ASSET_DEPRECIATION_SCHEDULER=true`. Most companies press Run Depreciation at
  month end.

## Corrections

Tag, purchase date, serial number, category and rate can be edited; a tag another asset has answers
409 `TAG_TAKEN`. The purchase cost cannot (409 `COST_BOOKED`): it went to the ledger when the asset was
registered.

## Found and fixed on 2026-12-29

No company had used the register for real yet, so no books were wrong.

- The screen asked for a percentage and the server read it as a fraction per month, so 12.5 would have written
  the whole asset off in its first run.
- The first run never applied: the month column was NULL and the check did not allow for that.
- Asset events had no `tenant_id` in the payload and treasury skipped them, so no asset reached the ledger.
- A completed transfer ignored a failed asset update.

## Open

- KRA capital allowance classes and percentages are written into the inventory-ui form. Treasury should serve
  them, checked against the current Income Tax Act.
- Dispose / retire in the list retires the asset without a disposal record; the Disposals tab does it properly.
- Several currencies: the events say KES.
