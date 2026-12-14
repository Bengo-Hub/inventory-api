package signatures

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
)

type stubSource struct {
	png     []byte
	version string
	err     error
	delay   time.Duration
	tenant  string
}

func (s *stubSource) UserSignatureInTenant(_ context.Context, tenantID, _ string) ([]byte, string, error) {
	s.tenant = tenantID
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.png, s.version, s.err
}

// memStore is an in-memory stand-in for object storage.
type memStore struct {
	remote bool
	putErr error
	objs   map[string][]byte
}

func (m *memStore) Remote() bool { return m.remote }
func (m *memStore) Key(o objectstore.Owner, mediaType string, parts ...string) (string, error) {
	return "inventory/" + o.TenantID + "/" + mediaType + "/" + strings.Join(parts, "/"), nil
}
func (m *memStore) Put(_ context.Context, key string, data []byte, _ string) error {
	if m.putErr != nil {
		return m.putErr
	}
	if m.objs == nil {
		m.objs = map[string][]byte{}
	}
	m.objs[key] = append([]byte(nil), data...)
	return nil
}
func (m *memStore) Get(_ context.Context, key string) ([]byte, string, error) {
	b, ok := m.objs[key]
	if !ok {
		return nil, "", objectstore.ErrNotFound
	}
	return b, "image/png", nil
}

func TestNilServiceAnswersNoSignature(t *testing.T) {
	var s *Service
	if got := s.Capture(context.Background(), uuid.New(), uuid.New()); got != (Copy{}) {
		t.Fatalf("nil service captured %+v", got)
	}
	u := uuid.New()
	if got := s.ForDocument(context.Background(), uuid.New(), &u, "k"); got != nil {
		t.Fatalf("nil service returned an image")
	}
}

func TestCaptureStoresFixedCopy(t *testing.T) {
	src := &stubSource{png: []byte("png-bytes"), version: "v7"}
	st := &memStore{remote: true}
	s := New(src, st, nil)
	tenant, user := uuid.New(), uuid.New()
	c := s.Capture(context.Background(), tenant, user)
	if c.Version != "v7" || c.Key == "" {
		t.Fatalf("capture = %+v", c)
	}
	if !strings.Contains(c.Key, "/signatures/approvals/"+user.String()+"/") || !strings.HasSuffix(c.Key, ".png") {
		t.Fatalf("unexpected key %q", c.Key)
	}
	if src.tenant != tenant.String() {
		t.Fatalf("tenant passed as %q", src.tenant)
	}
	// The user replaces their signature: the document still prints the copy taken at approval.
	src.png, src.version = []byte("new-signature"), "v8"
	if got := string(s.ForDocument(context.Background(), tenant, &user, c.Key)); got != "png-bytes" {
		t.Fatalf("document printed %q, want the fixed copy", got)
	}
}

func TestCaptureWithoutRemoteStorageKeepsVersionOnly(t *testing.T) {
	s := New(&stubSource{png: []byte("x"), version: "v1"}, &memStore{remote: false}, nil)
	if c := s.Capture(context.Background(), uuid.New(), uuid.New()); c.Key != "" || c.Version != "v1" {
		t.Fatalf("capture = %+v", c)
	}
	s = New(&stubSource{png: []byte("x"), version: "v1"}, &memStore{remote: true, putErr: errors.New("r2 down")}, nil)
	if c := s.Capture(context.Background(), uuid.New(), uuid.New()); c.Key != "" || c.Version != "v1" {
		t.Fatalf("capture after put failure = %+v", c)
	}
}

func TestNoSignatureApprovesUnsigned(t *testing.T) {
	s := New(&stubSource{}, &memStore{remote: true}, nil)
	if c := s.Capture(context.Background(), uuid.New(), uuid.New()); c != (Copy{}) {
		t.Fatalf("capture = %+v", c)
	}
	s = New(&stubSource{err: errors.New("auth-api down")}, &memStore{remote: true}, nil)
	if c := s.Capture(context.Background(), uuid.New(), uuid.New()); c != (Copy{}) {
		t.Fatalf("capture on error = %+v", c)
	}
}

func TestDocumentFallsBackToCurrent(t *testing.T) {
	s := New(&stubSource{png: []byte("current"), version: "v2"}, &memStore{remote: true}, nil)
	u := uuid.New()
	if got := string(s.ForDocument(context.Background(), uuid.New(), &u, "")); got != "current" {
		t.Fatalf("got %q", got)
	}
	if got := s.ForDocument(context.Background(), uuid.New(), nil, "missing-key"); got != nil {
		t.Fatalf("no approver and no copy should print blank")
	}
}

func TestCancelledContextDoesNotWait(t *testing.T) {
	s := New(&stubSource{png: []byte{1}, version: "v1", delay: 2 * time.Second}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if got := s.Current(ctx, uuid.New(), uuid.New()); got != nil {
		t.Fatalf("cancelled lookup returned an image")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancelled lookup waited %v", time.Since(start))
	}
}
