package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/netguard"
)

func TestFetchWooImageRetriesServerErrorsOnly(t *testing.T) {
	saved := wooImageBackoff
	wooImageBackoff = []time.Duration{0, 0}
	defer func() { wooImageBackoff = saved }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky.png":
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte("img"))
		case "/gone.png":
			calls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/huge.png":
			_, _ = w.Write([]byte(strings.Repeat("x", wooImageMaxBytes+1)))
		}
	}))
	defer srv.Close()
	client := netguard.Client(netguard.Options{AllowHTTP: true, AllowPrivate: true})
	ctx := context.Background()

	if data, err := fetchWooImage(ctx, client, srv.URL+"/flaky.png"); err != nil || string(data) != "img" || calls.Load() != 3 {
		t.Fatalf("flaky: data %q err %v calls %d", data, err, calls.Load())
	}
	calls.Store(0)
	if _, err := fetchWooImage(ctx, client, srv.URL+"/gone.png"); err == nil || calls.Load() != 1 {
		t.Fatalf("404 retried or accepted: err %v calls %d", err, calls.Load())
	}
	if _, err := fetchWooImage(ctx, client, srv.URL+"/huge.png"); err == nil {
		t.Fatal("oversized image accepted")
	}
}

func TestFetchWooImageRefusesPrivateHosts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer srv.Close()
	client := netguard.Client(netguard.Options{AllowHTTP: true})
	if _, err := fetchWooImage(context.Background(), client, srv.URL+"/a.png"); err == nil {
		t.Fatal("a private address was fetched")
	}
}

func TestMetaStrings(t *testing.T) {
	if got := metaStrings([]any{"https://a/1.jpg", " ", 3, "https://a/2.jpg"}); len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	if got := metaStrings([]string{"x"}); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if metaStrings(nil) != nil {
		t.Fatal("nil gave a list")
	}
}
