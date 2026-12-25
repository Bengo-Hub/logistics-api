// Package yearrecap is logistics' Year in Review: the business's delivery year, and each
// rider's own year, in the shared httpware/recap shape.
//
// The numbers come from this service's own tasks, assignments, proofs of delivery and rider
// ratings, through SQL aggregates (queries.go) that follow the analytics endpoints' rules.
// They are computed when asked and kept in Redis, a running year for the refresh cooldown and
// a finished year for a day, so no snapshot table or job is needed.
package yearrecap

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Source names logistics' cards in a combined recap.
const Source = "logistics"

// finalCacheTTL keeps a finished year's recap; the owner can refresh it after the cooldown.
const finalCacheTTL = 24 * time.Hour

// Service computes the recaps.
type Service struct {
	store    *Store
	settings recap.OverrideStore
	cache    *sharedcache.Aside
	log      *zap.Logger
	now      func() time.Time
}

// NewService builds the service. A nil cache computes every time.
func NewService(store *Store, settings recap.OverrideStore, cache *sharedcache.Aside, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{store: store, settings: settings, cache: cache, log: log.Named("yearrecap"), now: time.Now}
}

func cacheKey(tenantID uuid.UUID, scope recap.Scope, subject uuid.UUID, year int) string {
	return sharedcache.Key("logistics", "recap", string(scope), tenantID.String(), subject.String(), strconv.Itoa(year))
}

// Business returns the tenant's delivery year, or nil when that year is not open.
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeBusiness, uuid.Nil, year)
}

// Rider returns one rider's own year, or nil when the year is not open or staff recaps are off.
func (s *Service) Rider(ctx context.Context, tenantID, fleetMemberID uuid.UUID, year int) (*recap.Recap, error) {
	return s.get(ctx, tenantID, recap.ScopeStaff, fleetMemberID, year)
}

// Launcher returns the business recap the dashboard banner promotes now, or nil outside the season.
func (s *Service) Launcher(ctx context.Context, tenantID uuid.UUID) (*recap.Recap, error) {
	year, ok := s.Settings(ctx, tenantID).LauncherYear(s.now())
	if !ok {
		return nil, nil
	}
	return s.Business(ctx, tenantID, year)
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
		return s.compute(ctx, tenantID, scope, subject, w, st, now)
	})
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ErrRefreshTooSoon is returned inside the refresh cooldown.
var ErrRefreshTooSoon = errors.New("yearrecap: refreshed too recently")

// Refresh drops the cached business recap so the next read computes it again. Inside the
// cooldown it returns ErrRefreshTooSoon and how long to wait.
func (s *Service) Refresh(ctx context.Context, tenantID uuid.UUID, year int) (time.Duration, error) {
	st := s.Settings(ctx, tenantID)
	key := cacheKey(tenantID, recap.ScopeBusiness, uuid.Nil, year)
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
	f, err := s.store.figures(ctx, tenantID, subject, w.From, w.CoveredTo, st.Timezone)
	if err != nil {
		return recap.Recap{}, err
	}
	onTime := 0.0
	if f.SLACount > 0 {
		onTime = math.Round(float64(f.OnTime)/float64(f.SLACount)*1000) / 10
	}
	distance := math.Round(f.DistanceKm*10) / 10

	var b *recap.Builder
	if scope == recap.ScopeStaff {
		b = recap.NewBuilder(recap.ScopeStaff, subject.String(), Source, w, st).
			Stat("rider_deliveries", float64(f.Delivered), "deliveries").
			Stat("rider_distance", distance, "km").
			Stat("rider_on_time", onTime, "%")
		if f.Ratings > 0 {
			b.Stat("rider_rating", math.Round(f.Rating*10)/10, "stars")
		}
		if f.WeekdayCount > 0 {
			b.Peak("rider_busiest_weekday", recap.WeekdayLabel(f.BusiestWeekday, st.Locale), float64(f.WeekdayCount), "deliveries")
		}
	} else {
		lastFrom, lastTo := st.SameSpanLastYear(w)
		before, err := s.store.deliveredBetween(ctx, tenantID, lastFrom, lastTo)
		if err != nil {
			return recap.Recap{}, err
		}
		b = recap.NewBuilder(recap.ScopeBusiness, "", Source, w, st).
			Stat("logistics_deliveries", float64(f.Delivered), "deliveries").
			Stat("logistics_on_time", onTime, "%").
			Stat("logistics_avg_time", math.Round(f.AvgMinutes), "minutes").
			Stat("logistics_distance", distance, "km").
			Peak("logistics_top_zone", f.TopZone, float64(f.TopZoneCount), "deliveries").
			Peak("logistics_busiest_month", recap.MonthLabel(f.BestMonth, st.Locale), float64(f.MonthCount), "deliveries")
		if f.WeekdayCount > 0 {
			b.Peak("logistics_busiest_weekday", recap.WeekdayLabel(f.BusiestWeekday, st.Locale), float64(f.WeekdayCount), "deliveries")
		}
		if f.HourCount > 0 {
			b.Peak("logistics_busiest_hour", recap.HourLabel(f.BusiestHour, st.Locale), float64(f.HourCount), "deliveries")
		}
		b.Stat("logistics_riders", float64(f.Riders), "riders").
			Growth("logistics_growth", float64(f.Delivered), float64(before), "deliveries")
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
