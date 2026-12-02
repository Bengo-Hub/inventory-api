package units

import (
	"math"
	"testing"

	"github.com/google/uuid"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestConvertForTot(t *testing.T) {
	tenant25, other := uuid.New(), uuid.New()
	SetTotLoader(func(id uuid.UUID) float64 {
		if id == tenant25 {
			return 25
		}
		return 0 // not configured: default
	})
	defer SetTotLoader(nil)

	if v, ok := ConvertFor(other, 1, "tot", "ml"); !ok || !near(v, 30) {
		t.Fatalf("default tot: got %v %v, want 30 ml", v, ok)
	}
	if v, ok := ConvertFor(tenant25, 2, "tot", "ml"); !ok || !near(v, 50) {
		t.Fatalf("tenant tot: got %v %v, want 50 ml", v, ok)
	}
	if v, ok := ConvertFor(other, 1, "tot", "l"); !ok || !near(v, 0.03) {
		t.Fatalf("tot to litre: got %v %v", v, ok)
	}
	if v, ok := ConvertFor(other, 750, "ml", "tot"); !ok || !near(v, 25) {
		t.Fatalf("750 ml in tots: got %v %v, want 25", v, ok)
	}
	if v, ok := ConvertFor(other, 3, "tot", "tots"); !ok || v != 3 {
		t.Fatalf("tot to tot: got %v %v", v, ok)
	}
	if v, ok := ConvertFor(other, 2, "kg", "g"); !ok || v != 2000 {
		t.Fatalf("non-tot conversion changed: %v %v", v, ok)
	}
	if _, ok := ConvertFor(other, 1, "tot", "g"); ok {
		t.Fatal("tot to grams must not convert")
	}
}
