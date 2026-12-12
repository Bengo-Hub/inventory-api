package reorder

import (
	"testing"

	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
)

var policy = tenantconfig.ReorderPolicy{LookbackDays: 30, LeadTimeDays: 7, CoverDays: 14}

func TestComputeFromVelocity(t *testing.T) {
	// 3 a day over 21 days of lead time plus cover is 63; 10 on hand and 20 on order leaves 33.
	sg := compute(10, 20, 3, 0, 0, policy)
	if sg.Suggested != 33 || sg.Target != 63 {
		t.Fatalf("suggested %v target %v, want 33 and 63", sg.Suggested, sg.Target)
	}
	if sg.DaysOfCover == nil || *sg.DaysOfCover != 3.33 {
		t.Fatalf("days of cover = %v, want 3.33", sg.DaysOfCover)
	}
}

func TestComputeEnoughStockNeedsNothing(t *testing.T) {
	if sg := compute(50, 20, 3, 0, 0, policy); sg.Suggested != 0 {
		t.Fatalf("suggested %v with 70 against a target of 63", sg.Suggested)
	}
}

func TestComputeReorderQuantityIsTheMinimumOrder(t *testing.T) {
	if sg := compute(60, 0, 3, 0, 24, policy); sg.Suggested != 24 {
		t.Fatalf("suggested %v, want the reorder quantity 24", sg.Suggested)
	}
}

func TestComputeNoSalesUsesReorderLevel(t *testing.T) {
	if sg := compute(2, 0, 0, 10, 0, policy); sg.Suggested != 8 || sg.DaysOfCover != nil {
		t.Fatalf("got %+v, want 8 to refill to the reorder level", sg)
	}
	if sg := compute(12, 0, 0, 10, 0, policy); sg.Suggested != 0 {
		t.Fatalf("suggested %v above the reorder level", sg.Suggested)
	}
	if sg := compute(0, 0, 0, 0, 0, policy); sg.Suggested != 0 {
		t.Fatalf("suggested %v for an item with no sales and no reorder level", sg.Suggested)
	}
}

func TestComputeNegativeStockCountsAsZero(t *testing.T) {
	if sg := compute(-5, 0, 1, 0, 0, policy); sg.Suggested != 21 {
		t.Fatalf("suggested %v, want 21", sg.Suggested)
	}
}

func TestSortByUrgency(t *testing.T) {
	a, b := 5.0, 1.0
	list := []Suggestion{{SKU: "none-high", Available: 9}, {SKU: "five", DaysOfCover: &a}, {SKU: "none-low", Available: 1}, {SKU: "one", DaysOfCover: &b}}
	sortByUrgency(list)
	want := []string{"one", "five", "none-low", "none-high"}
	for i, w := range want {
		if list[i].SKU != w {
			t.Fatalf("position %d = %s, want %s", i, list[i].SKU, w)
		}
	}
}
