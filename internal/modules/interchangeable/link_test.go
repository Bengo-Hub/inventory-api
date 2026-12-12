package interchangeable

import (
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
)

func TestReadWriteRoundTrip(t *testing.T) {
	alt := uuid.New()
	meta := map[string]any{"keep": "me"}
	out := Write(meta, Link{Group: "  Cooking Oil 1L ", Alternatives: []uuid.UUID{alt}})
	if out["keep"] != "me" {
		t.Fatal("other metadata must stay")
	}
	if _, touched := meta[MetaKey]; touched {
		t.Fatal("Write must not change its input")
	}
	got := Read(out)
	if got.Group != "cooking oil 1l" || len(got.Alternatives) != 1 || got.Alternatives[0] != alt {
		t.Fatalf("round trip: %+v", got)
	}
	// JSON from the database comes back as []any of strings.
	fromDB := map[string]any{MetaKey: map[string]any{"group": "x", "alternatives": []any{alt.String(), "junk"}}}
	if l := Read(fromDB); l.Group != "x" || len(l.Alternatives) != 1 {
		t.Fatalf("db shape: %+v", l)
	}
	if !Read(nil).Empty() {
		t.Fatal("no metadata means no link")
	}
	cleared := Write(out, Link{})
	if _, ok := cleared[MetaKey]; ok {
		t.Fatal("an empty link removes the key")
	}
}

func TestValidate(t *testing.T) {
	self := uuid.New()
	if err := Validate(Link{Group: "ok", Alternatives: []uuid.UUID{uuid.New()}}, self); err != nil {
		t.Fatal(err)
	}
	if Validate(Link{Alternatives: []uuid.UUID{self}}, self) == nil {
		t.Fatal("an item cannot be its own alternative")
	}
	long := make([]byte, MaxGroupLen+1)
	for i := range long {
		long[i] = 'a'
	}
	if Validate(Link{Group: string(long)}, self) == nil {
		t.Fatal("group too long")
	}
	many := make([]uuid.UUID, MaxAlternatives+1)
	for i := range many {
		many[i] = uuid.New()
	}
	if Validate(Link{Alternatives: many}, self) == nil {
		t.Fatal("too many alternatives")
	}
	d := uuid.New()
	if l := Normalize(Link{Alternatives: []uuid.UUID{d, d, uuid.Nil}}); len(l.Alternatives) != 1 {
		t.Fatalf("duplicates and nil ids are dropped: %v", l.Alternatives)
	}
}

func TestAssembleOrdersInStockFirstAndScopesWarehouses(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	shop, store := uuid.New(), uuid.New()
	items := []*ent.Item{{ID: a, Sku: "A", Name: "Alpha"}, {ID: b, Sku: "B", Name: "Beta"}, {ID: c, Sku: "C", Name: "Gamma"}}
	balances := []*ent.InventoryBalance{
		{ItemID: a, WarehouseID: store, OnHand: 9, Available: 9}, // not the outlet's warehouse
		{ItemID: b, WarehouseID: shop, OnHand: 2, Available: 2},
		{ItemID: c, WarehouseID: shop, OnHand: 5, Available: 4},
	}
	rel := map[uuid.UUID]string{a: RelationGroup, b: RelationGroup, c: RelationAlternative}
	got := assemble(items, balances, rel, map[uuid.UUID]struct{}{shop: {}})
	if got[0].Name != "Beta" || got[1].Name != "Gamma" || got[2].Name != "Alpha" || got[2].Available != 0 {
		t.Fatalf("order or scope: %+v", got)
	}
	if got[1].Relation != RelationAlternative || got[1].OnHand != 5 {
		t.Fatalf("relation and stock: %+v", got[1])
	}
	all := assemble(items, balances, rel, nil)
	if all[0].Name != "Alpha" || all[0].Available != 9 {
		t.Fatalf("no scope sums every warehouse: %+v", all)
	}
}

func TestEnabled(t *testing.T) {
	if Enabled(nil) {
		t.Fatal("off by default")
	}
	if !Enabled(map[string]any{SettingKey: map[string]any{"enabled": true}}) {
		t.Fatal("on when the tenant switches it on")
	}
	if err := ValidateSetting(map[string]any{SettingKey: map[string]any{"enabled": "yes"}}); err == nil {
		t.Fatal("enabled must be a boolean")
	}
	if err := ValidateSetting(map[string]any{}); err != nil {
		t.Fatal(err)
	}
}
