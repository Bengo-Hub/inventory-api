package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestProjectsLookupReadsEveryPageAsTheCaller(t *testing.T) {
	tenantID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "caller" || r.Header.Get("X-Tenant-ID") != tenantID.String() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		n := projectOptionsPageSize
		if r.URL.Query().Get("page") == "2" {
			n = 3
		}
		rows := make([]string, n)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"id":"%s","name":"Project %d","status":"active"}`, uuid.New(), i)
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
	}))
	defer srv.Close()

	p := &projectsLookup{baseURL: srv.URL}
	rows, err := p.list(context.Background(), tenantID, uuid.Nil, "caller")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != projectOptionsPageSize+3 || rows[0].Name != "Project 0" || rows[0].Status != "active" {
		t.Fatalf("got %d projects, first %+v", len(rows), rows[0])
	}
	if _, err := p.list(context.Background(), tenantID, uuid.Nil, "someone else"); err == nil {
		t.Fatal("a refused caller must get an error, not an empty list")
	}
}

// projects-api shows a member only their own projects, so one user's cached list must never answer
// another user.
func TestProjectsLookupCachesPerUser(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer rdb.Close()
	ctx := context.Background()

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprintf(w, `{"data":[{"id":"%s","name":"%s"}]}`, uuid.New(), r.Header.Get("Authorization"))
	}))
	defer srv.Close()

	p := &projectsLookup{baseURL: srv.URL, cache: sharedcache.New(rdb, nil)}
	tenantID := uuid.New()
	for _, user := range []struct {
		id   uuid.UUID
		name string
	}{{uuid.New(), "first"}, {uuid.New(), "second"}} {
		for range 2 {
			rows, err := p.list(ctx, tenantID, user.id, user.name)
			if err != nil || len(rows) != 1 || rows[0].Name != user.name {
				t.Fatalf("%s got %+v, %v", user.name, rows, err)
			}
		}
	}
	if calls != 2 {
		t.Errorf("projects-api was asked %d times, want once per user", calls)
	}
}
