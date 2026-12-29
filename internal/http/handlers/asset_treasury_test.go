package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"

	entasset "github.com/bengobox/inventory-service/internal/ent/asset"
	"github.com/bengobox/inventory-service/internal/ent/outboxevent"
)

// Treasury hears of every change it works with (class, name, purchase date, a cost that comes
// later) and of nothing else, and a booked asset leaves the register by a disposal only.
func TestAssetChangesReachTreasury(t *testing.T) {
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
	routes.Delete("/inventory/assets/{assetID}", h.DeleteAsset)
	e.router = routes

	_, made := e.call(http.MethodPost, "/inventory/assets", map[string]any{"asset_tag": "VAN-1", "name": "Van"})
	path := "/inventory/assets/" + made["id"].(string)
	put := func(wantCode, wantEvents int, body map[string]any) map[string]any {
		t.Helper()
		code, out := e.call(http.MethodPut, path, body)
		if n := e.events("asset.updated"); code != wantCode || n != wantEvents {
			t.Fatalf("%v: answered %d with %d events, want %d and %d (%v)", body, code, n, wantCode, wantEvents, out)
		}
		return out
	}
	put(http.StatusOK, 0, map[string]any{"name": "Van", "notes": "Blue", "location": "Yard"})
	put(http.StatusOK, 1, map[string]any{"name": "Van", "kra_ca_class": "CA_VEHICLE_COMMERCIAL"})
	put(http.StatusOK, 1, map[string]any{"name": "Van", "kra_ca_class": "CA_VEHICLE_COMMERCIAL"})
	put(http.StatusOK, 2, map[string]any{"name": "Van", "purchase_date": "2026-03-01T00:00:00Z"})
	if out := put(http.StatusOK, 3, map[string]any{"name": "Van", "purchase_cost": 900000}); out["book_value"] != float64(900000) {
		t.Errorf("a first cost is the book value: %v", out["book_value"])
	}
	put(http.StatusConflict, 3, map[string]any{"name": "Van", "purchase_cost": 800000})

	last := e.client.OutboxEvent.Query().Where(outboxevent.TenantID(e.tenant), outboxevent.EventTypeEQ("asset.updated")).
		Order(outboxevent.ByCreatedAt()).AllX(ctx)[2]
	var sent struct {
		Payload struct {
			ID       string  `json:"id"`
			Cost     float64 `json:"purchase_cost"`
			Class    string  `json:"ca_class_code"`
			Bought   string  `json:"purchase_date"`
			TenantID string  `json:"tenant_id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(last.Payload, &sent); err != nil {
		t.Fatal(err)
	}
	if p := sent.Payload; p.ID != made["id"] || p.Cost != 900000 || p.Class != "CA_VEHICLE_COMMERCIAL" || p.Bought == "" || p.TenantID != e.tenant.String() {
		t.Errorf("event: %+v", p)
	}

	if code, out := e.call(http.MethodDelete, path, nil); code != http.StatusConflict {
		t.Errorf("a booked asset was retired without a disposal: %d %v", code, out)
	}
	_, other := e.call(http.MethodPost, "/inventory/assets", map[string]any{"asset_tag": "BOX-1", "name": "Box"})
	other2 := "/inventory/assets/" + other["id"].(string)
	if code, _ := e.call(http.MethodDelete, other2, nil); code != http.StatusOK {
		t.Errorf("an asset without a cost can be retired, got %d", code)
	}
	if code, _ := e.call(http.MethodPut, other2, map[string]any{"name": "Box", "purchase_cost": 10}); code != http.StatusConflict {
		t.Errorf("a retired asset took a cost, got %d", code)
	}
	if got := e.client.Asset.Query().Where(entasset.AssetTag("BOX-1"), entasset.TenantID(e.tenant)).OnlyX(ctx); got.Status != entasset.StatusRetired {
		t.Errorf("status %s", got.Status)
	}
}
