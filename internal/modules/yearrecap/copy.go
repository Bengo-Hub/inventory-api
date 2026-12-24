package yearrecap

import "github.com/Bengo-Hub/httpware/recap"

// Wording of inventory's card keys. The shared commerce keys (best_month, top_items and the
// rest) speak of sales, so stock has its own.
func init() {
	words := []struct {
		key    string
		en, sw recap.Copy
	}{
		{"inventory_units_moved", recap.Copy{Title: "Units moved", Caption: "{display} units went out of stock in {year}."}, recap.Copy{Title: "Vipande vilivyotoka", Caption: "Vipande {display} vilitoka stoo mwaka {year}."}},
		{"inventory_top_movers", recap.Copy{Title: "Fastest movers", Caption: "The items that moved the most."}, recap.Copy{Title: "Zilizotoka kwa kasi", Caption: "Bidhaa zilizotoka zaidi."}},
		{"inventory_busiest_month", recap.Copy{Title: "Busiest month", Caption: "{label} moved the most stock: {display} units."}, recap.Copy{Title: "Mwezi wenye shughuli", Caption: "{label} ulitoa bidhaa nyingi zaidi: vipande {display}."}},
		{"inventory_busiest_weekday", recap.Copy{Title: "Busiest day of the week", Caption: "{label} was the busiest day for stock going out."}, recap.Copy{Title: "Siku yenye shughuli", Caption: "{label} ndiyo siku ambayo bidhaa nyingi zilitoka."}},
		{"inventory_busiest_hour", recap.Copy{Title: "Busiest hour", Caption: "Most stock went out between {label}."}, recap.Copy{Title: "Saa yenye shughuli", Caption: "Bidhaa nyingi zilitoka kati ya {label}."}},
		{"inventory_packs_opened", recap.Copy{Title: "Packs opened", Caption: "{display} sealed packs were opened into loose units."}, recap.Copy{Title: "Paketi zilizofunguliwa", Caption: "Paketi {display} zilifunguliwa kuwa vipande."}},
		{"inventory_packs_auto", recap.Copy{Title: "Opened at the till", Caption: "{display} packs opened on their own when a sale needed them."}, recap.Copy{Title: "Zilizofunguliwa wakati wa mauzo", Caption: "Paketi {display} zilifunguliwa zenyewe mauzo yalipozihitaji."}},
		{"inventory_receipts", recap.Copy{Title: "Deliveries received", Caption: "{display} supplier deliveries came in."}, recap.Copy{Title: "Mizigo iliyopokelewa", Caption: "Mizigo {display} kutoka kwa wasambazaji ilipokelewa."}},
		{"inventory_received_value", recap.Copy{Title: "Stock bought in", Caption: "{display} worth of stock was received."}, recap.Copy{Title: "Thamani ya bidhaa zilizoingia", Caption: "Bidhaa za thamani ya {display} zilipokelewa."}},
		{"inventory_top_supplier", recap.Copy{Title: "Top supplier", Caption: "{label} delivered the most: {display}."}, recap.Copy{Title: "Msambazaji mkuu", Caption: "{label} alileta zaidi: {display}."}},
		{"inventory_biggest_delivery_day", recap.Copy{Title: "Biggest delivery day", Caption: "{label} brought in the most stock: {display} units."}, recap.Copy{Title: "Siku kubwa ya mizigo", Caption: "Tarehe {label} bidhaa nyingi zaidi ziliingia: vipande {display}."}},
		{"inventory_transfers", recap.Copy{Title: "Transfers received", Caption: "{display} stock transfers arrived where they were sent."}, recap.Copy{Title: "Uhamisho uliopokelewa", Caption: "Uhamisho {display} wa bidhaa ulifika ulikotumwa."}},
		{"inventory_counts", recap.Copy{Title: "Stock counts", Caption: "{display} stock counts were completed and approved."}, recap.Copy{Title: "Hesabu za stoo", Caption: "Hesabu {display} za stoo zilikamilika na kuidhinishwa."}},
		{"inventory_write_offs", recap.Copy{Title: "Written off", Caption: "{display} units were written off as damaged or expired."}, recap.Copy{Title: "Zilizoondolewa", Caption: "Vipande {display} viliondolewa kwa kuharibika au kuisha muda."}},
		{"inventory_growth", recap.Copy{Title: "Against last year", Caption: "Stock moved {change} than the same days last year."}, recap.Copy{Title: "Ukilinganisha na mwaka jana", Caption: "Bidhaa zilitoka {change} kuliko siku hizo mwaka jana."}},
		{"inventory_staff_counts", recap.Copy{Title: "Your stock counts", Caption: "You completed {display} stock counts in {year}."}, recap.Copy{Title: "Hesabu zako za stoo", Caption: "Ulikamilisha hesabu {display} za stoo mwaka {year}."}},
		{"inventory_staff_adjustments", recap.Copy{Title: "Your adjustments", Caption: "You recorded {display} stock adjustments."}, recap.Copy{Title: "Marekebisho yako", Caption: "Ulirekodi marekebisho {display} ya stoo."}},
		{"inventory_staff_receipts", recap.Copy{Title: "Deliveries you received", Caption: "You received {display} supplier deliveries."}, recap.Copy{Title: "Mizigo uliyopokea", Caption: "Ulipokea mizigo {display} kutoka kwa wasambazaji."}},
		{"inventory_staff_units_received", recap.Copy{Title: "Units you received", Caption: "{display} units came in through your hands."}, recap.Copy{Title: "Vipande ulivyopokea", Caption: "Vipande {display} vilipita mikononi mwako."}},
	}
	for _, w := range words {
		recap.RegisterCopy(w.key, w.en, w.sw)
	}
}
