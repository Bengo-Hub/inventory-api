package rbac

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bengobox/inventory-service/internal/rolesync"
)

// authSyncRequest is a verbatim copy of auth-api's syncServiceRolesRequest
// (internal/httpapi/handlers/rbac_handler.go). DisallowUnknownFields proves every field sent is one
// auth reads.
type authSyncRequest struct {
	Service  string `json:"service"`
	Complete bool   `json:"complete"`
	Roles    []struct {
		RoleCode    string   `json:"role_code"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Scope       string   `json:"scope"`
		Permissions []string `json:"permissions"`
		Customer    bool     `json:"customer"`
	} `json:"roles"`
}

func decodeAuthSync(t *testing.T, body []byte) authSyncRequest {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req authSyncRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("auth would not decode the payload: %v\n%s", err, body)
	}
	return req
}

func fakePerms(_ context.Context, code string) ([]string, error) {
	switch code {
	case RoleWarehouseManager:
		return []string{PermStockManage, PermItemsView}, nil
	case RoleStockClerk:
		return []string{PermStockView}, nil
	}
	return nil, errors.New("unknown role")
}

// The push carries the same two roles as before (codes, names, descriptions, scope inventory), now
// complete and with each global role's permission codes; neither is a customer role.
func TestSSOCataloguePayload(t *testing.T) {
	body, err := rolesync.Payload(ServiceTag, SSOCatalogue(context.Background(), fakePerms, nil))
	if err != nil {
		t.Fatal(err)
	}
	req := decodeAuthSync(t, body)
	if req.Service != "inventory" || !req.Complete || len(req.Roles) != 2 {
		t.Fatalf("request = %+v", req)
	}
	// Sorted by code: stock_clerk, warehouse_manager.
	sc, wm := req.Roles[0], req.Roles[1]
	if sc.RoleCode != RoleStockClerk || sc.Name != "Stock Clerk" || sc.Scope != "inventory" || sc.Customer ||
		!slices.Equal(sc.Permissions, []string{PermStockView}) {
		t.Errorf("stock_clerk = %+v", sc)
	}
	if wm.RoleCode != RoleWarehouseManager || wm.Name != "Warehouse Manager" || wm.Description == "" ||
		!slices.Equal(wm.Permissions, []string{PermItemsView, PermStockManage}) {
		t.Errorf("warehouse_manager = %+v", wm)
	}
}

// A failed permission read keeps the role (without permissions) and reports the error.
func TestSSOCataloguePermissionReadFails(t *testing.T) {
	var failed []string
	roles := SSOCatalogue(context.Background(), func(context.Context, string) ([]string, error) {
		return nil, errors.New("db down")
	}, func(code string, _ error) { failed = append(failed, code) })
	if len(roles) != 2 || len(failed) != 2 || roles[0].Permissions != nil {
		t.Fatalf("roles=%+v failed=%v", roles, failed)
	}
}

// fakeAPIKey is a test fixture, not a credential.
const fakeAPIKey = "fixture-key" // secret-scan:allow

func catalogueSyncer(url string, attempts int) *rolesync.Syncer {
	return rolesync.New(rolesync.Config{AuthURL: url, APIKey: fakeAPIKey, Service: ServiceTag, MaxAttempts: attempts,
		BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond, CallTimeout: time.Second},
		func(ctx context.Context) ([]rolesync.Role, error) { return SSOCatalogue(ctx, fakePerms, nil), nil })
}

// A failing auth is retried with the key and a decodable body each time, then the push succeeds.
func TestSSOCatalogueSyncRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rolesync.SyncPath || r.Header.Get("X-API-Key") != fakeAPIKey {
			t.Errorf("bad request %s key=%q", r.URL.Path, r.Header.Get("X-API-Key"))
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		decodeAuthSync(t, buf.Bytes())
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"synced":true}`))
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 6).Sync(context.Background()); err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

// An auth that never recovers gets exactly the configured attempts, then an error; a 401 is not retried.
func TestSSOCatalogueSyncGivesUp(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 4).Sync(context.Background()); err == nil || calls != 4 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}

	var denied int32
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&denied, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv401.Close()
	if err := catalogueSyncer(srv401.URL, 4).Sync(context.Background()); err == nil || denied != 1 {
		t.Fatalf("err=%v calls=%d", err, denied)
	}
}
