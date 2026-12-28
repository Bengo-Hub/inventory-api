package handlers

import (
	"context"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entpo "github.com/bengobox/inventory-service/internal/ent/purchaseorder"
	entpoline "github.com/bengobox/inventory-service/internal/ent/purchaseorderline"
	entreq "github.com/bengobox/inventory-service/internal/ent/requisition"
	entreqline "github.com/bengobox/inventory-service/internal/ent/requisitionline"
	"github.com/bengobox/inventory-service/internal/ent/stockadjustment"
)

// An approved requisition is met line by line: a line leaves stock (issue) or goes on a purchase
// order. What already happened to a line is read from the records themselves, the stock
// adjustments that carry the requisition's reference and the purchase orders linked to it, so a
// repeated click or a second person never issues or orders the same line again.

type lineFulfilment string

const (
	lineOpen    lineFulfilment = ""
	lineIssued  lineFulfilment = "issued"
	lineOrdered lineFulfilment = "ordered"
)

// requisitionQtyTolerance absorbs float rounding when quantities are compared.
const requisitionQtyTolerance = 0.0001

// requisitionLineQty is the quantity to hand out or order: the approver's figure when there is one.
func requisitionLineQty(l *ent.RequisitionLine) float64 {
	if l.ApprovedQuantity != nil {
		return *l.ApprovedQuantity
	}
	return l.Quantity
}

// linePool holds quantities still to be matched to requisition lines, per item. Each quantity is
// used once, so two lines of the same item need two records.
type linePool map[uuid.UUID][]float64

func (p linePool) drop(itemID uuid.UUID, i int) {
	p[itemID] = append(p[itemID][:i:i], p[itemID][i+1:]...)
}

func (p linePool) takeEqual(itemID uuid.UUID, qty float64) bool {
	for i, q := range p[itemID] {
		if math.Abs(q-qty) <= requisitionQtyTolerance {
			p.drop(itemID, i)
			return true
		}
	}
	return false
}

func (p linePool) takeAny(itemID uuid.UUID) bool {
	if len(p[itemID]) == 0 {
		return false
	}
	p.drop(itemID, 0)
	return true
}

// matchRequisitionLines pairs lines with what was issued and ordered. An issue always has the
// line's own quantity. A buyer may change the quantity on the purchase order, so an ordered line
// is matched on the same quantity first and on the item alone after that.
func matchRequisitionLines(lines []*ent.RequisitionLine, issued, ordered linePool) map[uuid.UUID]lineFulfilment {
	out := make(map[uuid.UUID]lineFulfilment, len(lines))
	pass := func(state lineFulfilment, take func(l *ent.RequisitionLine) bool) {
		for _, l := range lines {
			if l.ItemID != nil && out[l.ID] == lineOpen && take(l) {
				out[l.ID] = state
			}
		}
	}
	pass(lineIssued, func(l *ent.RequisitionLine) bool { return issued.takeEqual(*l.ItemID, requisitionLineQty(l)) })
	pass(lineOrdered, func(l *ent.RequisitionLine) bool { return ordered.takeEqual(*l.ItemID, requisitionLineQty(l)) })
	pass(lineOrdered, func(l *ent.RequisitionLine) bool { return ordered.takeAny(*l.ItemID) })
	return out
}

// requisitionFulfilment reads what already happened to each line; a line missing from the map is
// still open. Cancelled purchase orders do not count.
func requisitionFulfilment(ctx context.Context, c *ent.Client, rq *ent.Requisition, lines []*ent.RequisitionLine) (map[uuid.UUID]lineFulfilment, error) {
	itemIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if l.ItemID != nil {
			itemIDs = append(itemIDs, *l.ItemID)
		}
	}
	if len(itemIDs) == 0 {
		return map[uuid.UUID]lineFulfilment{}, nil
	}
	adjustments, err := c.StockAdjustment.Query().
		Where(
			stockadjustment.TenantID(rq.TenantID),
			stockadjustment.ItemIDIn(itemIDs...),
			stockadjustment.Reference(rq.ReferenceNumber),
			stockadjustment.ReasonIn(stockadjustment.ReasonProjectIssue, stockadjustment.ReasonInternalConsumption),
			stockadjustment.QuantityChangeLT(0),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}
	issued := linePool{}
	for _, a := range adjustments {
		issued[a.ItemID] = append(issued[a.ItemID], -a.QuantityChange)
	}
	poIDs, err := c.PurchaseOrder.Query().
		Where(entpo.TenantID(rq.TenantID), entpo.RequisitionID(rq.ID), entpo.StatusNEQ(entpo.StatusCancelled)).
		IDs(ctx)
	if err != nil {
		return nil, err
	}
	ordered := linePool{}
	if len(poIDs) > 0 {
		poLines, err := c.PurchaseOrderLine.Query().Where(entpoline.PoIDIn(poIDs...)).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, pl := range poLines {
			ordered[pl.ItemID] = append(ordered[pl.ItemID], pl.QuantityOrdered)
		}
	}
	return matchRequisitionLines(lines, issued, ordered), nil
}

// fulfilledStatus is the status a requisition reaches once no line is open: completed when every
// line left stock, ordered when at least one is on a purchase order. ok is false while a line is
// still open.
func fulfilledStatus(lines []*ent.RequisitionLine, done map[uuid.UUID]lineFulfilment) (status entreq.Status, ok bool) {
	status = entreq.StatusCompleted
	for _, l := range lines {
		switch done[l.ID] {
		case lineOpen:
			return "", false
		case lineOrdered:
			status = entreq.StatusOrdered
		}
	}
	return status, len(lines) > 0
}

// lockApprovedRequisition holds the requisition row until tx ends, so two people cannot issue or
// order it together. It returns false when the requisition is no longer approved: the second
// caller waits for the first, then sees the new status.
func lockApprovedRequisition(ctx context.Context, tx *ent.Tx, rq *ent.Requisition) (bool, error) {
	n, err := tx.Requisition.Update().
		Where(entreq.ID(rq.ID), entreq.TenantID(rq.TenantID), entreq.StatusEQ(entreq.StatusApproved)).
		SetUpdatedAt(time.Now()).
		Save(ctx)
	return n > 0, err
}

// requisitionLines loads the lines in the order they were entered.
func requisitionLines(ctx context.Context, c *ent.Client, rq *ent.Requisition) ([]*ent.RequisitionLine, error) {
	return c.RequisitionLine.Query().
		Where(entreqline.RequisitionID(rq.ID), entreqline.TenantID(rq.TenantID)).
		Order(ent.Asc(entreqline.FieldCreatedAt, entreqline.FieldID)).
		All(ctx)
}
