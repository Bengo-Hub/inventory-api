// Package signatures puts approvers' saved signatures on inventory approvals and documents.
//
// auth-api owns one signature per user. When someone approves, I take a fixed copy of the
// signature they hold at that moment and keep it in inventory's own private object storage
// (tenant-owned key, media type signatures), so the approval keeps the exact signature it was
// signed with even if the user later replaces or deletes theirs. The approval record carries the
// copy's key and the auth-api version; never the bytes. A document prints the fixed copy. An
// approval with nothing recorded (made before this, or while auth-api was unavailable) falls back
// to the user's current signature; one made by someone without a signature stays blank.
//
// Nothing here ever blocks an approval or a document: no signature, a slow auth-api or a storage
// failure all answer "nothing", and the document prints a blank line.
package signatures

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Source is the auth-client SignatureClient (authclient.NewSignatureClient), behind an interface
// so tests can stub it.
type Source interface {
	UserSignatureInTenant(ctx context.Context, tenantID, userID string) ([]byte, string, error)
	Invalidate(userID string)
}

// Store is the slice of objectstore.Store used here.
type Store interface {
	Remote() bool
	Key(owner objectstore.Owner, mediaType string, parts ...string) (string, error)
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Get(ctx context.Context, ref string) ([]byte, string, error)
	Owned(ref string) bool
	Delete(ctx context.Context, ref string) error
}

// Wait limits. The auth client retries on its own (3 attempts with backoff); a lookup still
// running when the limit passes carries on in the background and warms its cache.
const (
	captureWait  = 6 * time.Second
	documentWait = 8 * time.Second
	storeWait    = 8 * time.Second
)

// Copy is the fixed signature taken at approval. Key is empty when no copy could be stored (the
// version is still worth recording). Unsigned means auth-api confirmed the approver had no saved
// signature, so one they save later never appears on this approval. The zero Copy means nothing is
// known: an older approval, or auth-api did not answer.
type Copy struct {
	Key      string
	Version  string
	Unsigned bool
}

// Service is safe for concurrent use. A nil *Service is valid and answers "no signature".
type Service struct {
	src   Source
	store Store
	log   *zap.Logger
}

// New wraps the shared signature client and inventory's object storage. store may be nil: then
// approvals record the version only and documents print the current signature.
func New(src Source, store Store, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{src: src, store: store, log: log.Named("signatures")}
}

type result struct {
	png      []byte
	version  string
	answered bool // auth-api replied, even if only to say there is no signature
}

// lookup asks auth-api, waiting at most wait. Any failure or timeout answers the zero result.
func (s *Service) lookup(ctx context.Context, tenantID, userID uuid.UUID, wait time.Duration) result {
	if s == nil || s.src == nil || userID == uuid.Nil {
		return result{}
	}
	tenant := ""
	if tenantID != uuid.Nil {
		tenant = tenantID.String()
	}
	done := make(chan result, 1)
	go func() {
		png, version, err := s.src.UserSignatureInTenant(context.WithoutCancel(ctx), tenant, userID.String())
		if err != nil {
			s.log.Warn("signature lookup failed; carrying on without it",
				zap.String("user_id", userID.String()), zap.Error(err))
			done <- result{}
			return
		}
		done <- result{png: png, version: version, answered: true}
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case r := <-done:
		return r
	case <-t.C:
		s.log.Warn("signature lookup slow; carrying on without it", zap.String("user_id", userID.String()))
		return result{}
	case <-ctx.Done():
		return result{}
	}
}

// Capture takes the fixed copy of the approver's signature for an approval. The copy is stored
// under a content-addressed key (the PNG's SHA-256) in the tenant's private signatures area, so
// approvals signed with the same signature share one object and a stored copy never changes. A
// user without a signature answers an Unsigned copy: the approval goes ahead unsigned. The cached
// answer is dropped first, so a signature saved in the approve dialog a moment ago is seen.
func (s *Service) Capture(ctx context.Context, tenantID, userID uuid.UUID) Copy {
	if s == nil || s.src == nil || userID == uuid.Nil {
		return Copy{}
	}
	s.src.Invalidate(userID.String())
	r := s.lookup(ctx, tenantID, userID, captureWait)
	if !r.answered {
		return Copy{}
	}
	if len(r.png) == 0 || r.version == "" {
		return Copy{Unsigned: true}
	}
	out := Copy{Version: r.version}
	// Object storage only: Put would fall back to the local media volume, and signature bytes never
	// go on local disk.
	if s.store == nil || !s.store.Remote() || tenantID == uuid.Nil {
		return out
	}
	sum := sha256.Sum256(r.png)
	key, err := s.store.Key(objectstore.Owner{TenantID: tenantID.String()}, objectstore.TypeSignatures,
		"approvals", userID.String(), hex.EncodeToString(sum[:])+".png")
	if err != nil {
		s.log.Warn("signature copy key failed", zap.Error(err))
		return out
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWait)
	defer cancel()
	if err := s.store.Put(pctx, key, r.png, "image/png"); err != nil {
		s.log.Warn("storing the approval's signature copy failed; the document prints it only while the signature is unchanged",
			zap.String("user_id", userID.String()), zap.Error(err))
		return out
	}
	out.Key = key
	return out
}

// Fixed reads a stored approval copy, nil when it cannot be read.
func (s *Service) Fixed(ctx context.Context, key string) []byte {
	if s == nil || s.store == nil || key == "" {
		return nil
	}
	gctx, cancel := context.WithTimeout(ctx, storeWait)
	defer cancel()
	b, _, err := s.store.Get(gctx, key)
	if err != nil {
		if !errors.Is(err, objectstore.ErrNotFound) {
			s.log.Warn("reading an approval's signature copy failed", zap.String("key", key), zap.Error(err))
		}
		return nil
	}
	return b
}

// Current is the user's signature as auth-api holds it now, nil when there is none or auth-api
// did not answer in time.
func (s *Service) Current(ctx context.Context, tenantID, userID uuid.UUID) []byte {
	return s.lookup(ctx, tenantID, userID, documentWait).png
}

// ForDocument is the signature a document prints for an approver: the approval's fixed copy when
// one was stored. With only a version (the copy could not be stored) it is the approver's current
// signature while that is still the version they signed with, and with nothing recorded (older
// approvals) their current signature. An unsigned approval or an unreadable copy answers nil, a
// blank line, rather than a signature the approver did not use.
func (s *Service) ForDocument(ctx context.Context, tenantID uuid.UUID, approver *uuid.UUID, c Copy) []byte {
	if s == nil || c.Unsigned {
		return nil
	}
	if c.Key != "" {
		return s.Fixed(ctx, c.Key)
	}
	if approver == nil {
		return nil
	}
	r := s.lookup(ctx, tenantID, *approver, documentWait)
	if c.Version != "" && c.Version != r.version {
		return nil
	}
	return r.png
}
