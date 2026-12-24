// Package yearrecap is inventory's Year in Review: the business's stock year, one outlet's,
// and each staff member's own year, in the shared httpware/recap shape.
//
// The numbers come from this service's own consumptions, pack openings, goods receipts,
// transfers, adjustments and stock counts, through SQL aggregates (queries.go, staff.go).
// Sales money belongs to pos-api and never appears here. They are
// computed when asked and kept in Redis, a running year for the refresh cooldown and a
// finished year for a day, so no snapshot table or job is needed.
package yearrecap

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Source names inventory's cards in a combined recap.
const Source = "inventory"

// finalCacheTTL keeps a finished year's recap; the owner can refresh it after the cooldown.
const finalCacheTTL = 24 * time.Hour

// computeTimeout bounds one recap's queries, so a slow database fails the request quickly
// instead of holding it for the cache's own fetch limit.
const computeTimeout = 20 * time.Second

// Service computes the recaps.
type Service struct {
	store    *Store
	settings recap.OverrideStore
	cache    *sharedcache.Aside
	log      *zap.Logger
	now      func() time.Time
}

// NewService builds the service. A nil cache computes every time; a nil settings store uses
// the platform defaults only.
func NewService(store *Store, settings recap.OverrideStore, cache *sharedcache.Aside, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{store: store, settings: settings, cache: cache, log: log.Named("yearrecap"), now: time.Now}
}

func cacheKey(tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) string {
	return sharedcache.Key("inventory", "recap", string(scope), tenantID.String(), subject.String(), strconv.Itoa(year))
}

// Business returns the tenant's stock year, or nil when that year is not open.
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeBusiness, uuid.Nil, year)
}

// Outlet returns one outlet's stock year (the warehouses it owns), or nil when the year is not open.
func (s *Service) Outlet(ctx context.Context, tenantID, outletID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeOutlet, outletID, year)
}

// Staff returns one person's own year, or nil when the year is not open or staff recaps are off.
func (s *Service) Staff(ctx context.Context, tenantID, userID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeStaff, userID, year)
}

// Launcher returns the recap the dashboard banner promotes now (the business's, or one
// outlet's for branch staff), or nil outside the season.
func (s *Service) Launcher(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID) (*recap.Recap, error) {
	year, ok := s.Settings(ctx, tenantID).LauncherYear(s.now())
	if !ok {
		return nil, nil
	}
	return s.get(ctx, tenantID, scope, subject, year)
}

func (s *Service) get(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) (*recap.Recap, error) {
	st := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) || (scope == recap.ScopeStaff && !st.StaffRecaps) {
		return nil, nil
	}
	w := st.Window(year, now)
	ttl := st.RefreshCooldown()
	if w.Final {
		ttl = finalCacheTTL
	}
	r, err := sharedcache.GetOrSet(ctx, s.cache, cacheKey(tenantID, scope, subject, year), ttl, func(ctx context.Context) (recap.Recap, error) {
		cctx, cancel := context.WithTimeout(ctx, computeTimeout)
		defer cancel()
		return s.compute(cctx, tenantID, scope, subject, w, st, now)
	})
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ErrRefreshTooSoon is returned inside the refresh cooldown.
var ErrRefreshTooSoon = errors.New("yearrecap: refreshed too recently")

// Refresh drops one cached recap so the next read computes it again. Inside the cooldown it
// returns ErrRefreshTooSoon and how long to wait.
func (s *Service) Refresh(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) (time.Duration, error) {
	st := s.Settings(ctx, tenantID)
	key := cacheKey(tenantID, scope, subject, year)
	if rdb := s.cache.Client(); rdb != nil {
		if raw, err := rdb.Get(ctx, key).Bytes(); err == nil {
			var cached recap.Recap
			if json.Unmarshal(raw, &cached) == nil {
				if ok, wait := recap.RefreshAllowed(cached.ComputedAt, st, s.now()); !ok {
					return wait, ErrRefreshTooSoon
				}
			}
		}
	}
	s.cache.Invalidate(ctx, key)
	return 0, nil
}

func (s *Service) compute(ctx context.Context, tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, w recap.Window, st recap.Settings, now time.Time) (recap.Recap, error) {
	var (
		b   *recap.Builder
		err error
	)
	switch scope {
	case recap.ScopeStaff:
		b, err = s.staffCards(ctx, tenantID, subject, w, st)
	case recap.ScopeOutlet:
		var warehouses []uuid.UUID
		if warehouses, err = s.store.outletWarehouses(ctx, tenantID, subject); err == nil && len(warehouses) > 0 {
			b, err = s.stockCards(ctx, tenantID, scope, subject, warehouses, w, st)
		}
	default:
		b, err = s.stockCards(ctx, tenantID, scope, uuid.Nil, nil, w, st)
	}
	if err != nil {
		return recap.Recap{}, err
	}
	if b == nil {
		return empty(scope, subject, w, st, now), nil
	}
	r, err := b.Build(now)
	if errors.Is(err, recap.ErrNoActivity) {
		return empty(scope, subject, w, st, now), nil
	}
	return r, err
}

// empty is a year with nothing to show, so the viewer can say so.
func empty(scope recap.Scope, subject uuid.UUID, w recap.Window, st recap.Settings, now time.Time) recap.Recap {
	r := recap.Recap{
		Contract: recap.ContractVersion, Scope: scope, Year: w.Year, Label: st.Label,
		Locale: st.Locale, Timezone: st.Timezone, PeriodFrom: w.From, PeriodTo: w.To, CoveredTo: w.CoveredTo,
		Final: w.Final, ComputedAt: now.UTC(), Version: 1, Sources: []string{Source},
		Missing: []recap.MissingSource{{Source: Source, Reason: "no_activity"}}, Cards: []recap.Card{},
	}
	if subject != uuid.Nil {
		r.SubjectID = subject.String()
	}
	return r
}
