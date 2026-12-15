package signatures

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const purgeAttempts = 3

// purgeBackoff is the longest first wait between delete attempts; it doubles each time. A variable
// so tests can shorten it.
var purgeBackoff = 500 * time.Millisecond

// purgeKeysSQL lists the copies the tenant's approvals name: matrix steps keep theirs on the
// request's payload (approvals.SignaturesPayloadKey), direct approvals on their "approval.signed"
// audit entry.
const purgeKeysSQL = `
SELECT s.value->>'key' FROM approval_requests r
CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(r.payload->'approver_signatures') = 'object'
	THEN r.payload->'approver_signatures' ELSE '{}'::jsonb END) s
WHERE r.tenant_id = $1 AND s.value->>'key' <> ''
UNION
SELECT after_json->>'signature_key' FROM audit_logs
WHERE tenant_id = $1 AND action = 'approval.signed' AND after_json->>'signature_key' <> ''`

// PurgeTenant deletes the tenant's signature copies from object storage. Run it on a confirmed
// tenant purge, before the rows naming the copies go. A copy that cannot be deleted is logged and
// left, and never stops the purge.
func (s *Service) PurgeTenant(ctx context.Context, db *sql.DB, tenantID uuid.UUID) {
	if s == nil || s.store == nil || db == nil || tenantID == uuid.Nil {
		return
	}
	keys, err := purgeKeys(ctx, db, tenantID)
	if err != nil {
		s.log.Warn("tenant purge: signature copies not listed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
	}
	if n := s.deleteCopies(ctx, tenantID, keys); n > 0 {
		s.log.Info("tenant purge: signature copies deleted", zap.String("tenant_id", tenantID.String()), zap.Int("copies", n))
	}
}

func purgeKeys(ctx context.Context, db *sql.DB, tenantID uuid.UUID) (map[string]bool, error) {
	keys := map[string]bool{}
	rows, err := db.QueryContext(ctx, purgeKeysSQL, tenantID)
	if err != nil {
		return keys, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return keys, err
		}
		keys[key] = true
	}
	return keys, rows.Err()
}

// deleteCopies deletes the keys that are this tenant's signature copies and answers how many went.
func (s *Service) deleteCopies(ctx context.Context, tenantID uuid.UUID, keys map[string]bool) int {
	folder := "/" + tenantID.String() + "/" + objectstore.TypeSignatures + "/"
	deleted := 0
	for key := range keys {
		if !s.store.Owned(key) || !strings.Contains(key, folder) {
			s.log.Warn("tenant purge: not this tenant's signature copy; left alone", zap.String("key", key))
			continue
		}
		if err := s.deleteCopy(ctx, key); err != nil {
			s.log.Error("tenant purge: signature copy not deleted", zap.String("key", key), zap.Error(err))
			continue
		}
		deleted++
	}
	return deleted
}

func (s *Service) deleteCopy(ctx context.Context, key string) error {
	var err error
	for attempt := 0; attempt < purgeAttempts; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(time.Duration(rand.Int64N(int64(purgeBackoff<<(attempt-1))) + 1))
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		}
		dctx, cancel := context.WithTimeout(ctx, storeWait)
		err = s.store.Delete(dctx, key)
		cancel()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("gave up after %d attempts: %w", purgeAttempts, err)
}
