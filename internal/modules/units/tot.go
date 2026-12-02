package units

import (
	"sync/atomic"

	"github.com/google/uuid"
)

// DefaultTotML is the size of a tot (one spirits pour) when no tenant value is known: 30 ml, the
// pour Kenyan bars use. A tenant's own value comes from its inventory settings (tot_ml) through the
// loader the app installs, so this package stays free of storage.
const DefaultTotML = 30.0

var totLoader atomic.Value // func(uuid.UUID) float64

// SetTotLoader installs the lookup of a tenant's tot size in ml (0 or less means "use the default").
func SetTotLoader(f func(tenantID uuid.UUID) float64) { totLoader.Store(f) }

// TotML returns the tenant's tot size in ml: its configured value, else DefaultTotML.
func TotML(tenantID uuid.UUID) float64 {
	if f, ok := totLoader.Load().(func(uuid.UUID) float64); ok && f != nil {
		if v := f(tenantID); v > 0 {
			return v
		}
	}
	return DefaultTotML
}

// ConvertFor is Convert with the tenant's tot size: a tot is a volume of TotML(tenant) ml, so a
// recipe line of 1 tot against a spirit stocked in ml or in 750 ml bottles deducts the real pour.
// Without a tot on either side it is exactly Convert.
func ConvertFor(tenantID uuid.UUID, qty float64, from, to string) (float64, bool) {
	nf, nt := NormalizeUnit(from), NormalizeUnit(to)
	isTot := func(u string) bool { return u == "tot" || u == "tots" }
	switch {
	case isTot(nf) && isTot(nt):
		return qty, true
	case isTot(nf):
		return Convert(qty*TotML(tenantID), "ml", to)
	case isTot(nt):
		ml, ok := Convert(qty, from, "ml")
		if !ok {
			return qty, false
		}
		return ml / TotML(tenantID), true
	}
	return Convert(qty, from, to)
}
