package yearrecap

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// handsOnReasons are the adjustment reasons a person records by hand. Transfers, location
// moves, opening balances and service trips are left out: they are bookkeeping of stock that
// moved, not a correction someone made.
var handsOnReasons = []string{
	"damaged", "expired", "shrinkage", "found", "correction", "count_variance",
	"internal_consumption", "return", "other",
}

type staffFigures struct {
	Counts        int
	Adjustments   int
	Receipts      int
	UnitsReceived float64
}

// staff reads one person's own year, by the user id the rows store (counted_by, adjusted_by,
// received_by), in one round trip.
//
//   - counts: stock counts they counted that were approved in the year
//   - adjustments: distinct adjustments they recorded by hand; the lines of one bulk adjustment
//     or one manual pack opening share a reference and count once, and the sale path's own
//     pack openings (reference auto:...) are not theirs
//   - receipts and units: posted goods receipts they received, and the accepted units
func (s *Store) staff(ctx context.Context, tenantID, userID uuid.UUID, from, to time.Time) (staffFigures, error) {
	var f staffFigures
	err := s.db.QueryRowContext(ctx, `
SELECT
  (SELECT count(*) FROM stock_counts sc
    WHERE sc.tenant_id = $1 AND sc.counted_by = $4 AND sc.status = 'approved'
      AND coalesce(sc.approved_at, sc.updated_at) >= $2 AND coalesce(sc.approved_at, sc.updated_at) < $3),
  (SELECT count(DISTINCT coalesce(nullif(a.reference, ''), a.id::text)) FROM stock_adjustments a
    WHERE a.tenant_id = $1 AND a.adjusted_by = $4 AND a.reason = ANY($5::text[])
      AND a.adjusted_at >= $2 AND a.adjusted_at < $3
      AND coalesce(a.reference, '') NOT LIKE 'auto:%'),
  (SELECT count(*) FROM goods_receipts gr
    WHERE gr.tenant_id = $1 AND gr.received_by = $4 AND gr.status = 'posted'
      AND gr.received_date >= $2 AND gr.received_date < $3),
  (SELECT coalesce(sum(l.quantity_accepted), 0) FROM goods_receipts gr
    JOIN goods_receipt_lines l ON l.tenant_id = gr.tenant_id AND l.goods_receipt_id = gr.id
    WHERE gr.tenant_id = $1 AND gr.received_by = $4 AND gr.status = 'posted'
      AND gr.received_date >= $2 AND gr.received_date < $3)`,
		tenantID, from, to, userID, handsOnReasons).Scan(&f.Counts, &f.Adjustments, &f.Receipts, &f.UnitsReceived)
	return f, err
}
