package yearrecap

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/modules/items"
)

// The recap's SQL. Stock moved out is read from consumptions with the movement reports'
// reasons (items.UsageReasons) and the same line rules, so the recap and the Fast-Moving
// report agree on what moved. Receipts, pack openings and write-offs come from their own
// tables. Every figure is an aggregate in Postgres; nothing loads rows into memory. A nil
// warehouse list is the whole business, a list is one outlet's warehouses.

// movedLines is the FROM and WHERE of every movement figure: $1 tenant, $2 from, $3 to,
// $4 usage reasons, $5 warehouse ids (NULL means every warehouse).
const movedLines = `
FROM consumptions c
CROSS JOIN LATERAL jsonb_array_elements(c.items) AS line
WHERE c.tenant_id = $1 AND c.reason = ANY($4::text[])
  AND c.created_at >= $2 AND c.created_at < $3
  AND ($5::uuid[] IS NULL OR c.warehouse_id = ANY($5::uuid[]))
  AND btrim(coalesce(line->>'sku', '')) <> ''`

// postedReceipts is the FROM and WHERE of the receipt figures, with joins between them:
// $1 tenant, $2 from, $3 to, $4 warehouse ids. Only posted receipts count; a draft or
// cancelled one brought nothing in.
func postedReceipts(joins string) string {
	return `
FROM goods_receipts gr` + joins + `
WHERE gr.tenant_id = $1 AND gr.status = 'posted'
  AND gr.received_date >= $2 AND gr.received_date < $3
  AND ($4::uuid[] IS NULL OR gr.warehouse_id = ANY($4::uuid[]))`
}

// receiptLines joins a receipt's lines over goodsreceiptline_tenant_id_goods_receipt_id.
const receiptLines = `
JOIN goods_receipt_lines l ON l.tenant_id = gr.tenant_id AND l.goods_receipt_id = gr.id`

type businessFigures struct {
	UnitsMoved     float64
	BestMonth      time.Month
	MonthUnits     float64
	BusiestWeekday time.Weekday
	WeekdayUnits   float64
	BusiestHour    int
	HourUnits      float64
	TopMovers      []recap.Item
	PacksOpened    float64
	PacksAuto      float64
	Receipts       int
	Transfers      int
	Counts         int
	Currency       string
	ReceivedValue  float64
	TopSupplier    string
	SupplierValue  float64
	BigDay         time.Time
	BigDayUnits    float64
	WrittenOff     float64
}

// Store runs the recap's SQL.
type Store struct{ db *sql.DB }

// NewStore wraps the service's database handle.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// outletWarehouses are the warehouses an outlet owns, the same rule as the stock reports'
// outlet scope: shared warehouses with no outlet are left out, so a central store's stock is
// not counted at every outlet. An outlet with none gets an empty, non-nil list.
func (s *Store) outletWarehouses(ctx context.Context, tenantID, outletID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM warehouses WHERE tenant_id = $1 AND outlet_id = $2`, tenantID, outletID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) business(ctx context.Context, tenantID uuid.UUID, warehouses []uuid.UUID, from, to time.Time, tz string, topN int) (businessFigures, error) {
	var f businessFigures
	wh := items.WarehouseParam(warehouses)
	if err := s.movement(ctx, &f, tenantID, wh, from, to, tz, topN); err != nil {
		return f, err
	}
	// One round trip for the counted figures. Pack openings by the sale path carry an auto:
	// reference (stock.autoBreakBulk). A transfer counts once it is received, at an outlet when
	// either end is one of its warehouses. Each subquery leads with tenant_id on an existing
	// index: stock_breakdowns (tenant_id), goods_receipts (tenant_id, status), stock_transfers
	// (tenant_id, status), stock_counts (tenant_id, status), stock_adjustments (tenant_id, reason).
	err := s.db.QueryRowContext(ctx, `
SELECT
  (SELECT coalesce(sum(parent_quantity), 0) FROM stock_breakdowns b
    WHERE b.tenant_id = $1 AND b.created_at >= $2 AND b.created_at < $3
      AND ($4::uuid[] IS NULL OR b.warehouse_id = ANY($4::uuid[]))),
  (SELECT coalesce(sum(parent_quantity), 0) FROM stock_breakdowns b
    WHERE b.tenant_id = $1 AND b.created_at >= $2 AND b.created_at < $3
      AND ($4::uuid[] IS NULL OR b.warehouse_id = ANY($4::uuid[]))
      AND b.reference LIKE 'auto:%'),
  (SELECT count(*) `+postedReceipts("")+`),
  (SELECT count(*) FROM stock_transfers t
    WHERE t.tenant_id = $1 AND t.status = 'received'
      AND coalesce(t.received_at, t.updated_at) >= $2 AND coalesce(t.received_at, t.updated_at) < $3
      AND ($4::uuid[] IS NULL OR t.source_warehouse_id = ANY($4::uuid[]) OR t.destination_warehouse_id = ANY($4::uuid[]))),
  (SELECT count(*) FROM stock_counts sc
    WHERE sc.tenant_id = $1 AND sc.status = 'approved'
      AND coalesce(sc.approved_at, sc.updated_at) >= $2 AND coalesce(sc.approved_at, sc.updated_at) < $3
      AND ($4::uuid[] IS NULL OR sc.warehouse_id = ANY($4::uuid[]))),
  (SELECT coalesce(sum(-a.quantity_change), 0) FROM stock_adjustments a
    WHERE a.tenant_id = $1 AND a.reason IN ('damaged', 'expired') AND a.quantity_change < 0
      AND a.adjusted_at >= $2 AND a.adjusted_at < $3
      AND ($4::uuid[] IS NULL OR a.warehouse_id = ANY($4::uuid[])))`,
		tenantID, from, to, wh).Scan(&f.PacksOpened, &f.PacksAuto, &f.Receipts, &f.Transfers, &f.Counts, &f.WrittenOff)
	if err != nil || f.Receipts == 0 {
		return f, err
	}
	if err := s.receivedValue(ctx, &f, tenantID, wh, from, to); err != nil {
		return f, err
	}
	err = s.db.QueryRowContext(ctx, `
SELECT (gr.received_date AT TIME ZONE $5)::date, sum(l.quantity_accepted)`+postedReceipts(receiptLines)+`
GROUP BY 1
HAVING sum(l.quantity_accepted) > 0
ORDER BY 2 DESC, 1
LIMIT 1`, tenantID, from, to, wh, tz).Scan(&f.BigDay, &f.BigDayUnits)
	if err == sql.ErrNoRows {
		err = nil
	}
	return f, err
}

// movement fills the units moved, the month, weekday and hour peaks in the tenant's timezone
// (one pass with grouping sets) and the top movers.
func (s *Store) movement(ctx context.Context, f *businessFigures, tenantID uuid.UUID, wh any, from, to time.Time, tz string, topN int) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT m, d, h, coalesce(sum(qty), 0)
FROM (SELECT extract(month FROM c.created_at AT TIME ZONE $6)::int AS m,
             extract(dow FROM c.created_at AT TIME ZONE $6)::int AS d,
             extract(hour FROM c.created_at AT TIME ZONE $6)::int AS h,
             coalesce((line->>'quantity')::float8, 0) AS qty`+movedLines+`) x
GROUP BY GROUPING SETS ((), (m), (d), (h))
ORDER BY 4 DESC, 1, 2, 3`, tenantID, from, to, items.UsageReasons(), wh, tz)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m, d, h sql.NullInt64
		var n float64
		if err := rows.Scan(&m, &d, &h, &n); err != nil {
			return err
		}
		switch {
		case !m.Valid && !d.Valid && !h.Valid:
			f.UnitsMoved = n
		case m.Valid && n > f.MonthUnits:
			f.BestMonth, f.MonthUnits = time.Month(m.Int64), n
		case d.Valid && n > f.WeekdayUnits:
			f.BusiestWeekday, f.WeekdayUnits = time.Weekday(d.Int64), n
		case h.Valid && n > f.HourUnits:
			f.BusiestHour, f.HourUnits = int(h.Int64), n
		}
	}
	if err := rows.Err(); err != nil || f.UnitsMoved <= 0 {
		return err
	}
	return s.topMovers(ctx, f, tenantID, wh, from, to, topN)
}

// topMovers ranks items by units moved, named from the catalogue (the SKU when the item is
// gone). Only the top rows are looked up by name.
func (s *Store) topMovers(ctx context.Context, f *businessFigures, tenantID uuid.UUID, wh any, from, to time.Time, topN int) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT coalesce((SELECT i.name FROM items i WHERE i.tenant_id = $1 AND upper(btrim(i.sku)) = t.sku ORDER BY i.id LIMIT 1), t.sku), t.qty
FROM (SELECT upper(btrim(line->>'sku')) AS sku, coalesce(sum((line->>'quantity')::float8), 0) AS qty`+movedLines+`
      GROUP BY 1
      ORDER BY 2 DESC, 1
      LIMIT $6) t
ORDER BY t.qty DESC, t.sku`, tenantID, from, to, items.UsageReasons(), wh, topN)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it recap.Item
		if err := rows.Scan(&it.Label, &it.Value); err != nil {
			return err
		}
		f.TopMovers = append(f.TopMovers, it)
	}
	return rows.Err()
}

// receivedValue totals what was received (accepted quantity at the line's cost) by order
// currency and supplier. Money cards use the currency with the most value, so two currencies
// are never added together, and the top supplier is ranked within it.
func (s *Store) receivedValue(ctx context.Context, f *businessFigures, tenantID uuid.UUID, wh any, from, to time.Time) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT upper(btrim(coalesce(po.currency, ''))), coalesce(sp.name, ''), coalesce(sum(l.quantity_accepted * l.unit_cost), 0)`+
		postedReceipts(receiptLines+`
LEFT JOIN purchase_orders po ON po.id = gr.purchase_order_id AND po.tenant_id = gr.tenant_id
LEFT JOIN suppliers sp ON sp.id = gr.supplier_id AND sp.tenant_id = gr.tenant_id`)+`
GROUP BY 1, gr.supplier_id, sp.name`, tenantID, from, to, wh)
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		currency, supplier string
		value              float64
	}
	var all []row
	totals := map[string]float64{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.currency, &r.supplier, &r.value); err != nil {
			return err
		}
		all = append(all, r)
		totals[r.currency] += r.value
	}
	if err := rows.Err(); err != nil {
		return err
	}
	codes := make([]string, 0, len(totals))
	for c := range totals {
		codes = append(codes, c)
	}
	sort.Strings(codes) // a tie goes to the same currency every time
	for _, c := range codes {
		if c != "" && totals[c] > f.ReceivedValue {
			f.Currency, f.ReceivedValue = c, totals[c]
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].supplier < all[j].supplier })
	for _, r := range all {
		if r.currency == f.Currency && r.supplier != "" && r.value > f.SupplierValue {
			f.TopSupplier, f.SupplierValue = r.supplier, r.value
		}
	}
	return nil
}

// unitsMovedBetween is the units moved over a span, for the growth card.
func (s *Store) unitsMovedBetween(ctx context.Context, tenantID uuid.UUID, warehouses []uuid.UUID, from, to time.Time) (float64, error) {
	var n float64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(sum((line->>'quantity')::float8), 0)`+movedLines,
		tenantID, from, to, items.UsageReasons(), items.WarehouseParam(warehouses)).Scan(&n)
	return n, err
}
