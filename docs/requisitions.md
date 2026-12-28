# Requisitions: from request to goods

A requisition asks for catalogue goods (`inventory`), goods from outside the catalogue (`external_item`) or a service (`service`). It is approved once and then met line by line: a line is issued from stock or goes on a purchase order.

| Status | Meaning | What can happen next |
|---|---|---|
| `draft`, `rejected` | Being written, or sent back | Submit |
| `submitted`, `procurement_review` | Waiting for a decision | Review, approve, reject |
| `approved` | At least one line is still open | Issue from stock, order from a supplier |
| `ordered` | No line is open and at least one is on a purchase order | Receive the goods on the order |
| `completed` | Every line left stock | Nothing |

Review, approve and reject answer 409 from any other status, so an ordered or issued requisition is never approved and ordered a second time. The approval rules in `procurement-approvals.md` apply on submit.

## Creating

`POST /inventory/requisitions` saves the requisition and all its lines together or not at all. Each line needs a quantity above zero and, when it names an item, an item of this tenant. A line without a price is estimated at the item's cost per stock unit. The approval rules compare that total with their minimum amount, and the purchase order starts from it.

`outlet_id` is the branch the goods are for: the outlet's id, or the warehouse's own id when that warehouse is shared and belongs to no outlet. Purchase orders are delivered to that branch's warehouse, else to the tenant's default one.

`project_id` is optional and puts the cost on a project. `GET /inventory/lookups/projects` lists the tenant's projects for the form. It reads them from projects-api (`PROJECTS_API_URL`) with the caller's own token and keeps them for a minute per user, because projects-api shows a member only their own projects. When projects-api does not answer it returns 502, and the form still works without a project.

## What approval does by itself

Approval raises one draft purchase order per supplier for every line whose supplier is known (the line's own, else the item's preferred supplier). Lines without a supplier stay open and the requisition stays `approved`, so staff can order or issue them.

A project's stock request is not ordered by itself when the branch already holds all the goods. It stays `approved` to be issued to the project. Staff can still order instead.

## Issuing from stock

`POST /inventory/requisitions/{id}/issue` with `warehouse_id` and optional `notes`, for `inventory` requisitions. Each open line leaves the warehouse as a stock adjustment with the requisition's number as reference:

- with a project on the requisition the reason is `project_issue`, and treasury books the cost to that project;
- without a project it is `internal_consumption`, booked as supplies used.

A line is only issued when the warehouse has the full quantity free (not held for other orders). A short line is reported with what is available, and the rest go on. The answer lists every line, and is 422 when none could be issued.

## Ordering by hand

`POST /inventory/requisitions/{id}/convert-to-po` with `supplier_id` and `warehouse_id` orders all lines that are still open: catalogue items, outside goods linked to an item, and services. `lines_left` counts the lines that could not be ordered because they have no item. A `service` requisition needs neither field and creates one service delivery per open line instead.

## Why nothing is issued or ordered twice

What already happened to a line is read from the records: the adjustments that carry the requisition's number, and the lines of its purchase orders (cancelled orders do not count). Issuing and ordering lock the requisition while they run, so a second click or a second person waits, then finds only what is still open. `GET /inventory/requisitions/{id}` shows it per line as `fulfilment`: `issued`, `ordered` or empty.

The code is in `internal/http/handlers/extras_requisitions*.go`; the rule for matching lines is `matchRequisitionLines`.

## Events

| Event | When |
|---|---|
| `inventory.requisition.created`, `.submitted`, `.reviewing`, `.approved`, `.rejected` | The step was taken |
| `inventory.requisition.issued` | Lines left stock; carries `lines_issued`, `lines_total`, `status` and `project_id` |
| `inventory.requisition.ordered` | No line is open any more and at least one was ordered |
| `inventory.purchase_order.created` | One per purchase order, with `from_requisition_id` |
| `inventory.service_delivery.created` | One per service line with a provider and an amount |
