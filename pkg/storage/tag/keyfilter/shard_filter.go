package keyfilter

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

var (
	shardFilterPrometheusMetrics sync.Once

	shardFilterLookups = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag_key_filter",
			Name:      "lookups_total",
			Help:      "Number of tag lookups checked against a storage shard's key filter, by result.",
		},
		[]string{"result"},
	)
	shardFilterLookupsAbsent       = shardFilterLookups.WithLabelValues("Absent")
	shardFilterLookupsMayBePresent = shardFilterLookups.WithLabelValues("MayBePresent")
	shardFilterLookupsNoFilter     = shardFilterLookups.WithLabelValues("NoFilter")
)

// ShardFilter holds a copy of the key filter of a storage shard. It is
// periodically refreshed by merging in the shard's latest filter, and
// keys of tags written through this process are added to it directly,
// so that tags can be resolved immediately after being written.
//
// As filters only grow, merging preserves keys added locally. If a
// lookup is answered as absent incorrectly, for example because another
// storage frontend wrote the tag after the last refresh, the client
// merely recomputes the value and writes the tag again.
type ShardFilter struct {
	client tag_pb.ResolverClient
	filter atomic.Pointer[Filter]

	lock        sync.Mutex
	pendingKeys []tag.Key
}

// NewShardFilter creates a ShardFilter for a storage shard. Until the
// first refresh succeeds, all lookups are forwarded to the shard.
func NewShardFilter(client tag_pb.ResolverClient) *ShardFilter {
	shardFilterPrometheusMetrics.Do(func() {
		prometheus.MustRegister(shardFilterLookups)
	})
	return &ShardFilter{
		client: client,
	}
}

// Refresh obtains the shard's latest filter and merges it into the
// local copy.
func (sf *ShardFilter) Refresh(ctx context.Context) error {
	response, err := sf.client.GetKeyFilter(ctx, &emptypb.Empty{})
	if err != nil {
		return err
	}
	if h := response.GetHashCount(); h != HashCount {
		return status.Errorf(codes.FailedPrecondition, "Shard uses a hash count of %d, while %d is supported", h, HashCount)
	}
	newFilter, err := NewFromBytes(response.GetBits())
	if err != nil {
		return err
	}

	sf.lock.Lock()
	defer sf.lock.Unlock()
	if current := sf.filter.Load(); current != nil && current.Merge(newFilter) == nil {
		return nil
	}
	// First filter, or the shard changed the size of its filter.
	// Replay keys that were added before the first refresh.
	for _, key := range sf.pendingKeys {
		newFilter.Add(key)
	}
	sf.pendingKeys = nil
	sf.filter.Store(newFilter)
	return nil
}

// RefreshPeriodically calls Refresh() at a fixed interval until the
// context is cancelled. Failures are logged, and leave the previous
// copy of the filter in place.
func (sf *ShardFilter) RefreshPeriodically(ctx context.Context, clock clock.Clock, interval time.Duration, errorLogger util.ErrorLogger) {
	for {
		if err := sf.Refresh(ctx); err != nil && ctx.Err() == nil {
			errorLogger.Log(util.StatusWrap(err, "Failed to refresh tag key filter"))
		}
		timer, t := clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-t:
		}
	}
}

// Add a key of a tag that was written to the shard.
func (sf *ShardFilter) Add(key tag.Key) {
	if f := sf.filter.Load(); f != nil {
		f.Add(key)
		return
	}
	sf.lock.Lock()
	defer sf.lock.Unlock()
	if f := sf.filter.Load(); f != nil {
		f.Add(key)
		return
	}
	sf.pendingKeys = append(sf.pendingKeys, key)
}

// MayContain returns false if the shard certainly does not store a tag
// with the provided key.
func (sf *ShardFilter) MayContain(key tag.Key) bool {
	f := sf.filter.Load()
	if f == nil {
		shardFilterLookupsNoFilter.Inc()
		return true
	}
	if f.MayContain(key) {
		shardFilterLookupsMayBePresent.Inc()
		return true
	}
	shardFilterLookupsAbsent.Inc()
	return false
}

type filteringResolver struct {
	base   tag.Resolver[object.Namespace]
	filter *ShardFilter
}

// NewFilteringResolver creates a decorator for the tag resolver of a
// storage shard that answers lookups of tags the shard certainly does
// not store, without contacting it.
func NewFilteringResolver(base tag.Resolver[object.Namespace], filter *ShardFilter) tag.Resolver[object.Namespace] {
	return &filteringResolver{
		base:   base,
		filter: filter,
	}
}

func (r *filteringResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	if !r.filter.MayContain(key) {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, status.Error(codes.NotFound, "Record not found")
	}
	return r.base.ResolveTag(ctx, namespace, key, minimumTimestamp)
}

type filteringUpdater[TLease any] struct {
	base   tag.Updater[object.Namespace, TLease]
	filter *ShardFilter
}

// NewFilteringUpdater creates a decorator for the tag updater of a
// storage shard that adds the keys of tags that are written to the
// shard to its filter.
func NewFilteringUpdater[TLease any](base tag.Updater[object.Namespace, TLease], filter *ShardFilter) tag.Updater[object.Namespace, TLease] {
	return &filteringUpdater[TLease]{
		base:   base,
		filter: filter,
	}
}

func (u *filteringUpdater[TLease]) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease TLease) error {
	if err := u.base.UpdateTag(ctx, namespace, key, value, lease); err != nil {
		return err
	}
	u.filter.Add(key)
	return nil
}
