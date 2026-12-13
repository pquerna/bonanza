package caching

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	resolverPrometheusMetrics sync.Once

	resolverResolves = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "caching_resolver_resolves_total",
			Help:      "Number of calls to ResolveTag() that were received by the caching resolver, by how they were served.",
		},
		[]string{"result"},
	)
	resolverResolvesHit      = resolverResolves.WithLabelValues("Hit")
	resolverResolvesMiss     = resolverResolves.WithLabelValues("Miss")
	resolverResolvesExpired  = resolverResolves.WithLabelValues("Expired")
	resolverResolvesBypassed = resolverResolves.WithLabelValues("Bypassed")

	resolverBackgroundResolves = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "caching_resolver_background_resolves_total",
			Help:      "Number of tags that were resolved in the background, because they were served from the cache.",
		},
		[]string{"result"},
	)
	resolverBackgroundResolvesUnchanged = resolverBackgroundResolves.WithLabelValues("Unchanged")
	resolverBackgroundResolvesChanged   = resolverBackgroundResolves.WithLabelValues("Changed")
	resolverBackgroundResolvesEvicted   = resolverBackgroundResolves.WithLabelValues("Evicted")
	resolverBackgroundResolvesFailed    = resolverBackgroundResolves.WithLabelValues("Failed")

	resolverEntriesDropped = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "caching_resolver_entries_dropped_total",
			Help:      "Number of entries that were dropped from the cache when checking the state of storage.",
		},
		[]string{"reason"},
	)
	resolverEntriesDroppedStateUnavailable = resolverEntriesDropped.WithLabelValues("StateUnavailable")
	resolverEntriesDroppedStateChanged     = resolverEntriesDropped.WithLabelValues("StateChanged")
	resolverEntriesDroppedWatermark        = resolverEntriesDropped.WithLabelValues("Watermark")
	resolverEntriesDroppedCapacity         = resolverEntriesDropped.WithLabelValues("Capacity")
)

// StorageStateGetter is called to obtain the state of storage that
// determines whether cached results may still be used.
type StorageStateGetter func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error)

type cacheKey[TNamespace comparable] struct {
	namespace TNamespace
	key       tag.Key
}

type entry struct {
	signedValue tag.SignedValue
	// The time at which the last resolution of the tag against
	// storage that reported it as being complete was started.
	resolvedAt time.Time
	// Whether the entry was served from the cache since it was
	// last resolved against storage, meaning that it is part of
	// the dirty set.
	dirty bool
}

// Resolver is a decorator for tag.Resolver that keeps the results of
// successfully resolved tags that are complete in memory, and serves
// subsequent requests for the same tag from memory.
//
// The cache is soft state. A process that lacks an entry obtains the
// same result from storage. To ensure that the behavior of storage is
// not affected by the presence of the cache, no resolution is skipped.
// It is only deferred: every tag that is served from the cache is
// added to a dirty set. Run() periodically resolves all tags in the
// dirty set against storage, which renews leases the same way a
// resolution in the foreground would have, and replaces or evicts
// entries whose tags have changed.
//
// Entries are only served while they are younger than a maximum age,
// counted from the last time they were resolved against storage. The
// maximum age plus the duration for which callers rely on a resolved
// tag needs to be lower than the amount of time for which storage
// guarantees that a tag that was reported as being complete remains
// complete.
type Resolver[TNamespace comparable] struct {
	base               tag.Resolver[TNamespace]
	getStorageState    StorageStateGetter
	clock              clock.Clock
	refreshInterval    time.Duration
	refreshConcurrency int
	maximumAge         time.Duration
	maximumEntries     int

	lock    sync.Mutex
	entries map[cacheKey[TNamespace]]*entry
	dirty   []cacheKey[TNamespace]
	// Hash of the incarnations hashes of all replicas that was
	// observed by the last call to CheckStorageState().
	haveStateHash bool
	stateHash     [sha256.Size]byte
	// Incremented every time all entries are dropped. Results of
	// resolutions that were started before that may predate the
	// loss of data, and are discarded.
	epoch uint64
	// The highest watermark observed by CheckStorageState().
	// Results of resolutions that were started at or before it are
	// discarded.
	cutoff time.Time
}

// resolution contains the state of the cache at the time a
// resolution of a tag against storage was started.
type resolution struct {
	epoch     uint64
	startedAt time.Time
}

// startResolution captures the state of the cache before a tag is
// resolved against storage. r.lock must be held.
func (r *Resolver[TNamespace]) startResolution() resolution {
	return resolution{
		epoch:     r.epoch,
		startedAt: r.clock.Now(),
	}
}

var (
	_ tag.Resolver[struct{}]  = (*Resolver[struct{}])(nil)
	_ tag.StorageStateChecker = (*Resolver[struct{}])(nil)
)

// NewResolver creates a Resolver that caches results of a base
// resolver. Run() needs to be called for tags that are served from the
// cache to be resolved against storage.
func NewResolver[TNamespace comparable](
	base tag.Resolver[TNamespace],
	getStorageState StorageStateGetter,
	clock clock.Clock,
	refreshInterval time.Duration,
	refreshConcurrency int,
	maximumAge time.Duration,
	maximumEntries int,
) *Resolver[TNamespace] {
	resolverPrometheusMetrics.Do(func() {
		prometheus.MustRegister(resolverResolves)
		prometheus.MustRegister(resolverBackgroundResolves)
		prometheus.MustRegister(resolverEntriesDropped)
	})
	if refreshConcurrency < 1 {
		// errgroup.Group.SetLimit(0) would cause refreshing
		// to block indefinitely.
		refreshConcurrency = 1
	}
	return &Resolver[TNamespace]{
		base:               base,
		getStorageState:    getStorageState,
		clock:              clock,
		refreshInterval:    refreshInterval,
		refreshConcurrency: refreshConcurrency,
		maximumAge:         maximumAge,
		maximumEntries:     maximumEntries,

		entries: map[cacheKey[TNamespace]]*entry{},
	}
}

// ResolveTag resolves a tag, serving it from the cache if possible.
func (r *Resolver[TNamespace]) ResolveTag(ctx context.Context, namespace TNamespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	if minimumTimestamp != nil {
		// Completeness of the result depends on the
		// provided timestamp. Don't cache.
		return r.base.ResolveTag(ctx, namespace, key, minimumTimestamp)
	}

	k := cacheKey[TNamespace]{namespace: namespace, key: key}
	cacheControl := tag.CacheControlFromContext(ctx)
	r.lock.Lock()
	res := r.startResolution()
	if cacheControl != nil && cacheControl.Bypass {
		resolverResolvesBypassed.Inc()
	} else {
		now := res.startedAt
		if e, ok := r.entries[k]; ok {
			if now.Sub(e.resolvedAt) < r.maximumAge {
				if !e.dirty {
					e.dirty = true
					r.dirty = append(r.dirty, k)
				}
				signedValue := e.signedValue
				r.lock.Unlock()
				resolverResolvesHit.Inc()
				if cacheControl != nil {
					cacheControl.ServedFromCache = true
				}
				return signedValue, true, nil
			}
			delete(r.entries, k)
			resolverResolvesExpired.Inc()
		} else {
			resolverResolvesMiss.Inc()
		}
	}
	r.lock.Unlock()

	signedValue, complete, err := r.base.ResolveTag(ctx, namespace, key, nil)
	if cacheControl != nil && cacheControl.Bypass && cacheControl.NoStore {
		r.lock.Lock()
		delete(r.entries, k)
		r.lock.Unlock()
	} else {
		r.processResult(k, res, signedValue, complete, err /* mayInsert = */, true)
	}
	return signedValue, complete, err
}

// processResult updates the cache with the result of resolving a tag
// against storage. It returns whether an existing entry was left
// unchanged, replaced by a different value, or removed.
//
// Results of resolutions that were started before entries were
// dropped, or before the entry was last refreshed, are not stored. New
// entries are only inserted if mayInsert is set, so that entries
// that were dropped while a background resolution was in flight are
// not reinstated by it.
func (r *Resolver[TNamespace]) processResult(k cacheKey[TNamespace], res resolution, signedValue tag.SignedValue, complete bool, err error, mayInsert bool) (changed, evicted bool) {
	r.lock.Lock()
	defer r.lock.Unlock()
	e, hasEntry := r.entries[k]
	if err == nil && complete {
		if res.epoch != r.epoch || !res.startedAt.After(r.cutoff) {
			// Storage may have lost data after the
			// resolution was performed.
			return false, false
		}
		if hasEntry {
			if res.startedAt.Before(e.resolvedAt) {
				// The entry is based on a more recent
				// resolution.
				return false, false
			}
			changed = !e.signedValue.Equal(signedValue)
			e.signedValue = signedValue
			e.resolvedAt = res.startedAt
			return changed, false
		}
		if !mayInsert {
			return false, false
		}
		if len(r.entries) >= r.maximumEntries {
			// The cache is full. Drop an arbitrary entry.
			// This does not affect results, as the entry
			// is resolved against storage when needed
			// again.
			for kOther := range r.entries {
				delete(r.entries, kOther)
				resolverEntriesDroppedCapacity.Inc()
				break
			}
		}
		r.entries[k] = &entry{
			signedValue: signedValue,
			resolvedAt:  res.startedAt,
		}
		return false, false
	}
	if hasEntry && (err == nil || status.Code(err) == codes.NotFound) {
		// The tag no longer exists, or its graph is no longer
		// complete.
		delete(r.entries, k)
		return false, true
	}
	return false, false
}

// CheckStorageState obtains the state of storage, and drops entries
// that can no longer be trusted. All entries are dropped if the
// incarnations of the storage servers have changed, or if the state
// cannot be obtained. Entries that were resolved at or before the
// watermark are dropped as well, as leases can never be newer than
// the time at which they were observed.
func (r *Resolver[TNamespace]) CheckStorageState(ctx context.Context) error {
	now := r.clock.Now()
	response, err := r.getStorageState(ctx)
	if err != nil {
		r.lock.Lock()
		resolverEntriesDroppedStateUnavailable.Add(float64(len(r.entries)))
		clear(r.entries)
		r.epoch++
		r.haveStateHash = false
		r.lock.Unlock()
		return util.StatusWrap(err, "Failed to obtain the state of storage")
	}

	// Combine the incarnations of all replicas, and convert the
	// highest watermark from the clocks of the storage servers to
	// that of the local system. The time at which the watermark was
	// obtained lies in the past, which causes the watermark to be
	// overestimated.
	hasher := sha256.New()
	var cutoff time.Time
	for _, replica := range response.GetReplicas() {
		incarnationsHash := replica.GetIncarnationsHash()
		hasher.Write([]byte{byte(len(incarnationsHash))})
		hasher.Write(incarnationsHash)
		if watermark := replica.GetWatermark(); watermark.GetWatermark() != nil && watermark.GetObtainedAt() != nil {
			if c := now.Add(watermark.GetWatermark().AsTime().Sub(watermark.GetObtainedAt().AsTime())); c.After(cutoff) {
				cutoff = c
			}
		}
	}
	stateHash := hasher.Sum(nil)

	r.lock.Lock()
	defer r.lock.Unlock()
	cutoffRaised := cutoff.After(r.cutoff)
	if cutoffRaised {
		r.cutoff = cutoff
	}
	if !r.haveStateHash || !bytes.Equal(r.stateHash[:], stateHash) {
		resolverEntriesDroppedStateChanged.Add(float64(len(r.entries)))
		clear(r.entries)
		r.epoch++
		r.haveStateHash = true
		copy(r.stateHash[:], stateHash)
		return nil
	}
	if cutoffRaised {
		// Entries can only have been resolved at or before
		// the cutoff if it was raised.
		for k, e := range r.entries {
			if !e.resolvedAt.After(cutoff) {
				delete(r.entries, k)
				resolverEntriesDroppedWatermark.Inc()
			}
		}
	}
	return nil
}

// RefreshDirtyTags resolves all tags in the dirty set against storage,
// and empties the set. It is called periodically by Run().
func (r *Resolver[TNamespace]) RefreshDirtyTags(ctx context.Context) {
	r.lock.Lock()
	res := r.startResolution()
	dirty := r.dirty[:0:0]
	for _, k := range r.dirty {
		// Skip tags whose entries were dropped in the
		// meantime.
		if e, ok := r.entries[k]; ok && e.dirty {
			e.dirty = false
			dirty = append(dirty, k)
		}
	}
	r.dirty = nil
	r.lock.Unlock()

	var group errgroup.Group
	group.SetLimit(r.refreshConcurrency)
	for _, k := range dirty {
		group.Go(func() error {
			signedValue, complete, err := r.base.ResolveTag(ctx, k.namespace, k.key, nil)
			changed, evicted := r.processResult(k, res, signedValue, complete, err /* mayInsert = */, false)
			switch {
			case evicted || (err == nil && !complete) || status.Code(err) == codes.NotFound:
				resolverBackgroundResolvesEvicted.Inc()
			case err != nil:
				// Storage could not be reached. Keep the
				// tag in the dirty set, so that it is
				// attempted again. The entry is not
				// refreshed, meaning that it expires if
				// this persists.
				resolverBackgroundResolvesFailed.Inc()
				r.lock.Lock()
				if e, ok := r.entries[k]; ok && !e.dirty {
					e.dirty = true
					r.dirty = append(r.dirty, k)
				}
				r.lock.Unlock()
			case changed:
				resolverBackgroundResolvesChanged.Inc()
			default:
				resolverBackgroundResolvesUnchanged.Inc()
			}
			return nil
		})
	}
	group.Wait()
}

// Run periodically resolves all tags that were served from the cache
// against storage, until the context is canceled.
func (r *Resolver[TNamespace]) Run(ctx context.Context) {
	for {
		timer, timerChan := r.clock.NewTimer(r.refreshInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timerChan:
		}
		r.RefreshDirtyTags(ctx)
	}
}
