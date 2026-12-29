package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"

	"github.com/bengobox/inventory-service/internal/ent"
	entasset "github.com/bengobox/inventory-service/internal/ent/asset"
	"github.com/bengobox/inventory-service/internal/ent/outboxevent"
)

func TestMonthlyDepreciation(t *testing.T) {
	line, falling := entasset.DepreciationMethodStraightLine, entasset.DepreciationMethodDecliningBalance
	for name, tc := range map[string]struct {
		asset ent.Asset
		want  float64
	}{
		"12.5 percent a year on cost less salvage":  {ent.Asset{PurchaseCost: 100000, SalvageValue: 4000, DepreciationRate: 12.5, DepreciationMethod: line}, 1000},
		"later months stay the same, straight line": {ent.Asset{PurchaseCost: 100000, SalvageValue: 4000, BookValue: 50000, AccumulatedDepreciation: 50000, DepreciationRate: 12.5, DepreciationMethod: line}, 1000},
		"declining balance follows the book value":  {ent.Asset{PurchaseCost: 100000, BookValue: 40000, AccumulatedDepreciation: 60000, DepreciationRate: 30, DepreciationMethod: falling}, 1000},
		"whole cents":                         {ent.Asset{PurchaseCost: 1000, DepreciationRate: 10, DepreciationMethod: line}, 8.33},
		"stops at the salvage value":          {ent.Asset{PurchaseCost: 100000, SalvageValue: 4000, BookValue: 4300, AccumulatedDepreciation: 95700, DepreciationRate: 12.5, DepreciationMethod: line}, 300},
		"written off to zero stays at zero":   {ent.Asset{PurchaseCost: 1000, AccumulatedDepreciation: 1000, DepreciationRate: 10, DepreciationMethod: line}, 0},
		"no rate":                             {ent.Asset{PurchaseCost: 1000, DepreciationMethod: line}, 0},
		"salvage above the cost is no income": {ent.Asset{PurchaseCost: 1000, SalvageValue: 2000, DepreciationRate: 10, DepreciationMethod: line}, 0},
	} {
		if got := monthlyDepreciation(&tc.asset); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The first run of a new asset applies (its last month is still NULL), once per month, and treasury
// gets the amount, the fraction for a month and the tenant.
func TestAssetDepreciationRun(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	h := &InventoryExtrasHandler{log: zap.NewNop(), orm: e.client}
	routes := chi.NewRouter()
	routes.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), httpware.TenantIDKey, e.tenant.String())))
		})
	})
	routes.Post("/inventory/assets", h.CreateAsset)
	routes.Put("/inventory/assets/{assetID}", h.UpdateAsset)
	routes.Post("/inventory/assets/{assetID}/depreciation-run", h.RunAssetDepreciation)
	e.router = routes

	code, made := e.call(http.MethodPost, "/inventory/assets", map[string]any{"asset_tag": "LAP-1", "name": "Laptop", "purchase_cost": 96000})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, made)
	}
	path := "/inventory/assets/" + made["id"].(string)
	if code, _ = e.call(http.MethodPost, "/inventory/assets", map[string]any{"asset_tag": "LAP-1", "name": "Copy"}); code != http.StatusConflict {
		t.Errorf("a tag used twice answers %d, want 409", code)
	}
	if code, _ = e.call(http.MethodPost, path+"/depreciation-run?period=2026-11", nil); code != http.StatusConflict {
		t.Errorf("a run without a rate answers %d, want 409", code)
	}
	if code, _ = e.call(http.MethodPut, path, map[string]any{"name": "Laptop", "purchase_cost": 50000}); code != http.StatusConflict {
		t.Errorf("changing a booked cost answers %d, want 409", code)
	}
	if code, out := e.call(http.MethodPut, path, map[string]any{"asset_tag": "LAP-01", "name": "Laptop", "purchase_cost": 96000, "depreciation_rate": 25}); code != http.StatusOK || out["asset_tag"] != "LAP-01" {
		t.Fatalf("update: %d %v", code, out)
	}
	if code, out := e.call(http.MethodPost, path+"/depreciation-run?period=2026-11", nil); code != http.StatusAccepted || out["amount"] != float64(2000) {
		t.Fatalf("first run: %d %v", code, out)
	}
	if code, out := e.call(http.MethodPost, path+"/depreciation-run?period=2026-11", nil); code != http.StatusOK || out["status"] != "already_depreciated_this_period" {
		t.Errorf("same month again: %d %v", code, out)
	}
	if code, _ = e.call(http.MethodPost, path+"/depreciation-run?period=2026-12", nil); code != http.StatusAccepted {
		t.Errorf("next month: %d", code)
	}
	a := e.client.Asset.Query().Where(entasset.AssetTag("LAP-01")).OnlyX(ctx)
	if a.AccumulatedDepreciation != 4000 || a.BookValue != 92000 || a.CurrentValue != 92000 {
		t.Errorf("register: accumulated %v, book %v, current %v", a.AccumulatedDepreciation, a.BookValue, a.CurrentValue)
	}
	if n := e.events("asset.depreciation_due"); n != 2 {
		t.Errorf("events = %d, want 2", n)
	}
	for _, kind := range []string{"asset.created", "asset.depreciation_due"} {
		ev := e.client.OutboxEvent.Query().Where(outboxevent.TenantID(e.tenant), outboxevent.EventTypeEQ(kind)).FirstX(ctx)
		var sent struct {
			Payload struct {
				TenantID string  `json:"tenant_id"`
				Rate     float64 `json:"depreciation_rate"`
				Amount   float64 `json:"amount"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(ev.Payload, &sent); err != nil {
			t.Fatal(err)
		}
		if sent.Payload.TenantID != e.tenant.String() {
			t.Errorf("%s: payload tenant %q", kind, sent.Payload.TenantID)
		}
		if kind == "asset.depreciation_due" && (sent.Payload.Amount != 2000 || sent.Payload.Rate < 0.0208 || sent.Payload.Rate > 0.0209) {
			t.Errorf("depreciation event: %+v", sent.Payload)
		}
	}
}
