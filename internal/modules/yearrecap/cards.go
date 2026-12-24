package yearrecap

import (
	"context"
	"math"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
)

// stockCards builds the business or outlet recap from the stock figures. The builder drops
// zero cards, so a tenant that never opened a pack or never received a delivery simply has
// no such card.
func (s *Service) stockCards(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, warehouses []uuid.UUID, w recap.Window, st recap.Settings) (*recap.Builder, error) {
	f, err := s.store.business(ctx, tenantID, warehouses, w.From, w.CoveredTo, st.Timezone, st.TopListSize)
	if err != nil {
		return nil, err
	}
	lastFrom, lastTo := st.SameSpanLastYear(w)
	before, err := s.store.unitsMovedBetween(ctx, tenantID, warehouses, lastFrom, lastTo)
	if err != nil {
		return nil, err
	}
	subjectID := ""
	if subject != uuid.Nil {
		subjectID = subject.String()
	}
	b := recap.NewBuilder(scope, subjectID, Source, w, st).
		Stat("inventory_units_moved", round1(f.UnitsMoved), "units").
		Top("inventory_top_movers", "units", roundItems(f.TopMovers)).
		Peak("inventory_busiest_month", recap.MonthLabel(f.BestMonth, st.Locale), round1(f.MonthUnits), "units")
	if f.WeekdayUnits > 0 {
		b.Peak("inventory_busiest_weekday", recap.WeekdayLabel(f.BusiestWeekday, st.Locale), round1(f.WeekdayUnits), "units")
	}
	if f.HourUnits > 0 {
		b.Peak("inventory_busiest_hour", recap.HourLabel(f.BusiestHour, st.Locale), round1(f.HourUnits), "units")
	}
	b.Stat("inventory_packs_opened", round1(f.PacksOpened), "packs").
		Stat("inventory_packs_auto", round1(f.PacksAuto), "packs").
		Stat("inventory_receipts", float64(f.Receipts), "receipts")
	if f.Currency != "" {
		b.Stat("inventory_received_value", f.ReceivedValue, f.Currency).
			Peak("inventory_top_supplier", f.TopSupplier, f.SupplierValue, f.Currency)
	}
	if !f.BigDay.IsZero() {
		b.Peak("inventory_biggest_delivery_day", recap.DateLabel(f.BigDay, st.Locale), round1(f.BigDayUnits), "units")
	}
	b.Stat("inventory_transfers", float64(f.Transfers), "transfers").
		Stat("inventory_counts", float64(f.Counts), "counts").
		Stat("inventory_write_offs", round1(f.WrittenOff), "units").
		Growth("inventory_growth", round1(f.UnitsMoved), round1(before), "units")
	return b, nil
}

// staffCards builds one person's own year.
func (s *Service) staffCards(ctx context.Context, tenantID, userID uuid.UUID, w recap.Window, st recap.Settings) (*recap.Builder, error) {
	f, err := s.store.staff(ctx, tenantID, userID, w.From, w.CoveredTo)
	if err != nil {
		return nil, err
	}
	return recap.NewBuilder(recap.ScopeStaff, userID.String(), Source, w, st).
		Stat("inventory_staff_counts", float64(f.Counts), "counts").
		Stat("inventory_staff_adjustments", float64(f.Adjustments), "adjustments").
		Stat("inventory_staff_receipts", float64(f.Receipts), "receipts").
		Stat("inventory_staff_units_received", round1(f.UnitsReceived), "units"), nil
}

// round1 keeps one decimal: stock can move in fractions (kilograms, litres), and the card
// shows one decimal at most.
func round1(v float64) float64 { return math.Round(v*10) / 10 }

func roundItems(items []recap.Item) []recap.Item {
	out := make([]recap.Item, len(items))
	for i, it := range items {
		it.Value = round1(it.Value)
		out[i] = it
	}
	return out
}
