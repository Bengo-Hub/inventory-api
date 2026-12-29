package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"

	"github.com/bengobox/inventory-service/internal/ent"
	enttrf "github.com/bengobox/inventory-service/internal/ent/assettransfer"
)

func TestHolderChoice(t *testing.T) {
	id := uuid.New()
	for body, want := range map[string]holderChoice{
		`{}`:                                {},
		`{"to_user":null}`:                  {given: true},
		`{"to_user":""}`:                    {given: true},
		`{"to_user":"` + id.String() + `"}`: {given: true, id: &id},
	} {
		var got struct {
			ToUser holderChoice `json:"to_user"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		same := got.ToUser.given == want.given && (got.ToUser.id == nil) == (want.id == nil)
		if !same || (want.id != nil && *got.ToUser.id != *want.id) {
			t.Errorf("%s = %+v, want %+v", body, got.ToUser, want)
		}
	}
	var bad struct {
		ToUser holderChoice `json:"to_user"`
	}
	if json.Unmarshal([]byte(`{"to_user":"Asha"}`), &bad) == nil {
		t.Error("a name is not an employee id")
	}
}

func TestListEmployeeOptions(t *testing.T) {
	tenant, asked, status := uuid.New(), "", http.StatusOK
	erp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RequestURI()
		if r.Header.Get("X-API-Key") != "key" || r.Header.Get("X-Tenant-ID") != tenant.String() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"data":[{"id":"a","name":"Asha Mwangi","employee_number":"EMP/1","email":"asha@company.test","left":true}]}`)
	}))
	defer erp.Close()

	hasHR := true
	h := &InventoryExtrasHandler{log: zap.NewNop()}
	h.SetEmployeesLookup(erp.URL+"/", "key", func(_ context.Context, id, feature string) bool {
		return hasHR && id == tenant.String() && feature == hrFeature
	})
	get := func(query string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/inventory/lookups/employees"+query, nil)
		rec := httptest.NewRecorder()
		h.ListEmployeeOptions(rec, req.WithContext(context.WithValue(req.Context(), httpware.TenantIDKey, tenant.String())))
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, out := get("?q=asha")
	rows, _ := out["data"].([]any)
	if code != http.StatusOK || len(rows) != 1 || out["available"] != true || asked != "/api/v1/hrm/employees/lookup?limit=20&q=asha" {
		t.Fatalf("search: %d %v, asked %s", code, out, asked)
	}
	row := rows[0].(map[string]any)
	if row["name"] != "Asha Mwangi" || row["left"] != true {
		t.Errorf("row = %v", row)
	}
	if _, has := row["email"]; has {
		t.Error("the email of an employee must not leave erp for this")
	}
	if get("?ids=a,b"); asked != "/api/v1/hrm/employees/lookup?ids=a%2Cb" {
		t.Errorf("by id asked %s", asked)
	}
	status = http.StatusInternalServerError
	if code, _ = get("?q=asha"); code != http.StatusBadGateway {
		t.Errorf("a failing erp must not look like an empty staff list: %d", code)
	}
	asked, hasHR = "", false
	if code, out = get("?q=asha"); code != http.StatusOK || out["available"] != false || asked != "" {
		t.Errorf("a plan without HR: %d %v, asked %q", code, out, asked)
	}
}

// An asset is handed to a person, keeps that person when it only moves, and is in nobody's name once
// it is handed back. The edit form cannot change the holder.
func TestAssetCustodyFollowsTransfers(t *testing.T) {
	e := newGatedEnv(t)
	ctx := context.Background()
	h := &InventoryExtrasHandler{log: zap.NewNop(), orm: e.client}
	routes := chi.NewRouter()
	routes.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), httpware.TenantIDKey, e.tenant.String())))
		})
	})
	routes.Get("/inventory/assets", h.ListAssets)
	routes.Put("/inventory/assets/{assetID}", h.UpdateAsset)
	routes.Post("/inventory/assets/{assetID}/transfers", h.CreateAssetTransfer)
	completing := e.router
	e.router = routes

	laptop, spare := e.asset(45000), e.asset(100)
	asha, baraka := uuid.New(), uuid.New()
	path := "/inventory/assets/" + laptop.ID.String()
	move := func(body map[string]any) *ent.Asset {
		t.Helper()
		code, out := e.call(http.MethodPost, path+"/transfers", body)
		if code != http.StatusCreated {
			t.Fatalf("transfer %v: %d %v", body, code, out)
		}
		id := uuid.MustParse(out["id"].(string))
		e.client.AssetTransfer.UpdateOneID(id).SetStatus(enttrf.StatusApproved).ExecX(ctx)
		e.router = completing
		defer func() { e.router = routes }()
		if code, out = e.call(http.MethodPost, "/inventory/asset-transfers/"+id.String()+"/complete", nil); code != http.StatusOK {
			t.Fatalf("complete: %d %v", code, out)
		}
		return e.client.Asset.GetX(ctx, laptop.ID)
	}
	held := func(query string) float64 {
		t.Helper()
		code, out := e.call(http.MethodGet, "/inventory/assets?custodian_id="+query, nil)
		if code != http.StatusOK {
			t.Fatalf("list: %d %v", code, out)
		}
		return out["total"].(float64)
	}

	if a := move(map[string]any{"to_user": asha}); a.CustodianID == nil || *a.CustodianID != asha {
		t.Fatalf("after the hand-over: %v", a.CustodianID)
	}
	if a := move(map[string]any{"to_location": "Branch"}); a.CustodianID == nil || *a.CustodianID != asha || a.Location != "Branch" {
		t.Fatalf("after a move: %v at %q", a.CustodianID, a.Location)
	}
	if held(asha.String()+"&in_use=true") != 1 || held(baraka.String()) != 0 {
		t.Error("the list by holder is wrong")
	}
	e.client.Asset.UpdateOneID(spare.ID).SetCustodianID(asha).SetStatus("disposed").ExecX(ctx)
	if held(asha.String()+"&in_use=true") != 1 || held(asha.String()) != 2 {
		t.Error("a disposed asset is not in use")
	}
	if code, _ := e.call(http.MethodGet, "/inventory/assets?custodian_id=asha", nil); code != http.StatusBadRequest {
		t.Errorf("a wrong holder id answers %d, want 400", code)
	}
	if code, _ := e.call(http.MethodPut, path, map[string]any{"name": "Laptop", "custodian_id": baraka}); code != http.StatusConflict {
		t.Errorf("the edit form changed the holder: %d", code)
	}
	if code, _ := e.call(http.MethodPut, path, map[string]any{"name": "Laptop", "custodian_id": asha}); code != http.StatusOK {
		t.Errorf("saving the form with the same holder: %d", code)
	}
	if a := move(map[string]any{"to_location": "Store", "to_user": nil}); a.CustodianID != nil || a.Location != "Store" {
		t.Errorf("handed back: %v at %q", a.CustodianID, a.Location)
	}
	if code, _ := e.call(http.MethodPost, path+"/transfers", map[string]any{"reason": "?"}); code != http.StatusBadRequest {
		t.Errorf("a transfer to nowhere answers %d, want 400", code)
	}
}
