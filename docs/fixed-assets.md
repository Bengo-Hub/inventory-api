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

Tag, purchase date, serial number, category, class and rate can be edited; a tag another asset has answers
409 `TAG_TAKEN`. The purchase cost cannot (409 `COST_BOOKED`): it went to the ledger when the asset was
registered. An asset registered without a cost gets it by an edit, once, while it is in use.

An asset with a cost leaves the register by a disposal, which takes it off the books. Retiring it from the list
answers 409 `USE_DISPOSAL`, and the screen opens the Disposals tab instead. A completed disposal, the asset and
the event to treasury are one transaction.

## Capital allowance class

- `kra_ca_class` is the class the income tax return deducts the cost under. Inventory keeps the choice; treasury
  keeps the classes in force, their rates and the calculation.
- `GET /{tenant}/inventory/asset-classes` answers `{classes: [{code, name, notes}], available}`, read from
  treasury's `/s2s/{tenant}/statutory-rates?category=capital_allowance` and cached for ten minutes. The form
  lists them, so a change of the law needs no release here.
- `inventory.asset.updated` goes out when the class, the name, the purchase date or a first cost changes, in the
  transaction of the edit. It carries the same fields as `inventory.asset.created`, and treasury follows it.

## Found and fixed on 2026-12-29

No company had used the register for real yet, so no books were wrong.

- The screen asked for a percentage and the server read it as a fraction per month, so 12.5 would have written
  the whole asset off in its first run.
- The first run never applied: the month column was NULL and the check did not allow for that.
- Asset events had no `tenant_id` in the payload and treasury skipped them, so no asset reached the ledger.
- A completed transfer ignored a failed asset update.
- The form had its own list of capital allowance classes. Two of them (`CA_CLASS_2`, `CA_CLASS_4`) did not exist
  in treasury, so such an asset would have earned no allowance, and a class changed later never reached treasury.
- Dispose / retire in the list retired an asset and left its cost in the books.

## Open

- Several currencies: the events say KES.
