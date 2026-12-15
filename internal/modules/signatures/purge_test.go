package signatures

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPurgeDeletesOnlyTheTenantsCopies(t *testing.T) {
	old := purgeBackoff
	purgeBackoff = time.Millisecond
	t.Cleanup(func() { purgeBackoff = old })
	ctx, tenant, other, user := context.Background(), uuid.New(), uuid.New(), uuid.New()
	st := &memStore{remote: true, delFailures: 1} // one passing storage error is retried
	s := New(&stubSource{png: []byte("png"), version: "v1"}, st, nil)
	mine, theirs := s.Capture(ctx, tenant, user).Key, s.Capture(ctx, other, user).Key

	if n := s.deleteCopies(ctx, tenant, map[string]bool{mine: true, theirs: true, "elsewhere/x.png": true}); n != 1 {
		t.Fatalf("deleted %d copies, want 1", n)
	}
	if _, left := st.objs[mine]; left {
		t.Fatal("the tenant's copy is still stored")
	}
	if _, left := st.objs[theirs]; !left {
		t.Fatal("another tenant's copy was deleted")
	}

	// A store that keeps failing: bounded attempts, then the purge carries on.
	st.deletes, st.delFailures = 0, 100
	if n := s.deleteCopies(ctx, other, map[string]bool{theirs: true}); n != 0 || st.deletes != purgeAttempts {
		t.Fatalf("deleted %d after %d attempts, want 0 after %d", n, st.deletes, purgeAttempts)
	}
}
