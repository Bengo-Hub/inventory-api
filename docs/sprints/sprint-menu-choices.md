# Sprint: choices on a dish (December 2026)

A restaurant could not tell a cooking style (dry fry, wet fry) from an accompaniment (chips, kachumbari) on the menu, the docket or the receipt. This sprint gives every modifier group a kind and carries it from inventory to the kitchen. It covers inventory-api, inventory-ui, pos-api, pos-ui, ordering-backend and ordering-frontend.

## inventory-api
- [x] `modifier_groups.kind` with five fixed kinds. Empty means the kind is read from the name, so no data has to be moved.
- [x] Names of the kinds, printed words and ready-made groups as inherited settings (`/modifier-setup`).
- [x] One call adds a group to many dishes (`/modifier-groups/attach`).
- [x] Stock follows the unit of the option. Before, "20 g" of an item stocked in kg took 20 kg.
- [x] "No onions" leaves the onions in stock. Before, it took one more.
- [x] Saving a group keeps the ids of its options. Before, open bills lost their stock movement.
- [x] A group or option can only be linked to an item of the same company.
- [ ] Reverse one of two lines of the same dish with different choices exactly (see `docs/recipes.md`).
- [ ] A recipe chosen as a side still takes stock when the company has set its recipes to non-depleting.

## inventory-ui
- [x] Kind, amount and unit in the group form.
- [x] Add a ready-made or copied group to many dishes at once.
- [x] Rename the kinds and the words printed on dockets.

## pos-api and pos-ui
- [x] Dockets, kitchen screen, bills, receipts, previews and sale details print one line for each kind.
- [x] Stock of the choices also moves for online orders, voids and added quantity on a finished sale.
- [ ] Choose options for a dish that is added to a finished sale.
- [ ] Show the choices in the split payment window.

## ordering-backend and ordering-frontend
- [x] Kind and wording on the online menu, cart, order page and reorder.
- [ ] Refuse an order on the server when a required choice is missing. Today only the shop page checks it.
- [ ] List the dishes with their choices in the order emails (notifications-api templates).

## Release
1. inventory-api with migration `20261230120000_modifier_group_kind.sql`, then its seed.
2. pos-api and ordering-backend.
3. inventory-ui, pos-ui and ordering-frontend.

Each part works with the older version of the others: a group or a sale line without a kind prints as "Group: Option", as before.
