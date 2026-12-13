package caching_test

import (
	"context"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/caching"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeClock struct {
	clock.Clock
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

type fakeResult struct {
	signedValue tag.SignedValue
	complete    bool
	err         error
}

type fakeResolver struct {
	lock    sync.Mutex
	results map[tag.Key]fakeResult
	calls   int

	// If set, the call with this number obtains its result,
	// closes started and waits for release before returning it.
	// This simulates a response that is in flight.
	blockCall int
	started   chan struct{}
	release   chan struct{}
}

func (r *fakeResolver) ResolveTag(ctx context.Context, namespace struct{}, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	r.lock.Lock()
	r.calls++
	block := r.blockCall != 0 && r.calls == r.blockCall
	result, ok := r.results[key]
	r.lock.Unlock()
	if block {
		close(r.started)
		<-r.release
	}
	if !ok {
		return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
	}
	return result.signedValue, result.complete, result.err
}

// blockNextCall causes the next call against the fake resolver to
// block until the returned function is called.
func (r *fakeResolver) blockNextCall() (started <-chan struct{}, release func()) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.blockCall = r.calls + 1
	r.started = make(chan struct{})
	r.release = make(chan struct{})
	return r.started, func() { close(r.release) }
}

func (r *fakeResolver) getCalls() int {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.calls
}

func newValue(hash string) tag.SignedValue {
	return tag.SignedValue{
		Value: tag.Value{
			Reference: object.MustNewSHA256V1LocalReference(hash, 100, 0, 0, 0),
			Timestamp: time.Unix(1000, 0),
		},
	}
}

func TestResolver(t *testing.T) {
	ctx := context.Background()
	key1 := tag.Key{Hash: [32]byte{1}}
	key2 := tag.Key{Hash: [32]byte{2}}
	value1 := newValue("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969")
	value2 := newValue("78ae647dc5544d227130a0682a51e30bc7777fbb6d8a8f17007463a3ecd1d524")

	newResolver := func() (*fakeResolver, *fakeClock, *tag_pb.GetStorageStateResponse, *caching.Resolver[struct{}]) {
		base := &fakeResolver{results: map[tag.Key]fakeResult{
			key1: {signedValue: value1, complete: true},
		}}
		clock := &fakeClock{now: time.Unix(2000, 0)}
		state := tag_pb.GetStorageStateResponse_builder{
			Replicas: []*tag_pb.GetStorageStateResponse_Replica{
				tag_pb.GetStorageStateResponse_Replica_builder{
					IncarnationsHash: []byte{1},
				}.Build(),
			},
		}.Build()
		return base, clock, state, caching.NewResolver[struct{}](
			base,
			func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error) { return state, nil },
			clock,
			/* refreshInterval = */ time.Minute,
			/* refreshConcurrency = */ 4,
			/* maximumAge = */ 10*time.Minute,
			/* maximumEntries = */ 100,
		)
	}

	t.Run("HitAndDeferredResolve", func(t *testing.T) {
		base, _, _, resolver := newResolver()
		for i := 0; i < 5; i++ {
			cacheControl := tag.CacheControl{}
			signedValue, complete, err := resolver.ResolveTag(tag.NewContextWithCacheControl(ctx, &cacheControl), struct{}{}, key1, nil)
			require.NoError(t, err)
			require.True(t, complete)
			require.Equal(t, value1, signedValue)
			require.Equal(t, i > 0, cacheControl.ServedFromCache)
		}
		require.Equal(t, 1, base.calls)

		// The tag was served from the cache, so it must be
		// resolved against storage exactly once by the next
		// refresh, and not by the one after that.
		resolver.RefreshDirtyTags(ctx)
		require.Equal(t, 2, base.calls)
		resolver.RefreshDirtyTags(ctx)
		require.Equal(t, 2, base.calls)
	})

	t.Run("NotFoundAndIncompleteAreNotCached", func(t *testing.T) {
		base, _, _, resolver := newResolver()
		base.results[key2] = fakeResult{signedValue: value2, complete: false}
		for i := 0; i < 2; i++ {
			_, complete, err := resolver.ResolveTag(ctx, struct{}{}, key2, nil)
			require.NoError(t, err)
			require.False(t, complete)
			_, _, err = resolver.ResolveTag(ctx, struct{}{}, tag.Key{Hash: [32]byte{3}}, nil)
			require.Equal(t, codes.NotFound, status.Code(err))
		}
		require.Equal(t, 4, base.calls)
	})

	t.Run("MaximumAge", func(t *testing.T) {
		base, clock, _, resolver := newResolver()
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		clock.now = clock.now.Add(10*time.Minute - time.Second)
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 1, base.calls)
		clock.now = clock.now.Add(time.Second)
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 2, base.calls)
	})

	t.Run("RefreshReplacesAndEvicts", func(t *testing.T) {
		base, _, _, resolver := newResolver()
		base.results[key2] = fakeResult{signedValue: value2, complete: true}
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
			_, _, err = resolver.ResolveTag(ctx, struct{}{}, key2, nil)
			require.NoError(t, err)
		}
		require.Equal(t, 2, base.calls)

		// Key 1 now refers to another object, and key 2 is no
		// longer complete.
		base.results[key1] = fakeResult{signedValue: value2, complete: true}
		base.results[key2] = fakeResult{signedValue: value2, complete: false}
		resolver.RefreshDirtyTags(ctx)
		require.Equal(t, 4, base.calls)

		signedValue, complete, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.True(t, complete)
		require.Equal(t, value2, signedValue)
		require.Equal(t, 4, base.calls)

		_, complete, err = resolver.ResolveTag(ctx, struct{}{}, key2, nil)
		require.NoError(t, err)
		require.False(t, complete)
		require.Equal(t, 5, base.calls)
	})

	t.Run("Bypass", func(t *testing.T) {
		base, _, _, resolver := newResolver()
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		base.results[key1] = fakeResult{signedValue: value2, complete: true}
		signedValue, _, err := resolver.ResolveTag(tag.NewContextWithCacheControl(ctx, &tag.CacheControl{Bypass: true}), struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, value2, signedValue)
		require.Equal(t, 2, base.calls)

		// The bypassing call updated the cache.
		signedValue, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, value2, signedValue)
		require.Equal(t, 2, base.calls)
	})

	t.Run("StorageState", func(t *testing.T) {
		base, clock, state, resolver := newResolver()
		require.NoError(t, resolver.CheckStorageState(ctx))
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)

		// Unchanged state: the entry remains.
		clock.now = clock.now.Add(time.Second)
		require.NoError(t, resolver.CheckStorageState(ctx))
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 1, base.calls)

		// A watermark that lies before the time at which the
		// tag was resolved: the entry remains. The clock of
		// storage runs an hour ahead.
		storageNow := clock.now.Add(time.Hour)
		state.GetReplicas()[0].SetWatermark(object_pb.Watermark_builder{
			Watermark:  timestamppb.New(storageNow.Add(-10 * time.Second)),
			ObtainedAt: timestamppb.New(storageNow),
		}.Build())
		require.NoError(t, resolver.CheckStorageState(ctx))
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 1, base.calls)

		// A watermark at or after the time at which the tag was
		// resolved: the entry is dropped.
		state.GetReplicas()[0].SetWatermark(object_pb.Watermark_builder{
			Watermark:  timestamppb.New(storageNow),
			ObtainedAt: timestamppb.New(storageNow),
		}.Build())
		require.NoError(t, resolver.CheckStorageState(ctx))
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 2, base.calls)

		// Changed incarnations: all entries are dropped.
		clock.now = clock.now.Add(time.Second)
		state.GetReplicas()[0].SetIncarnationsHash([]byte{2})
		require.NoError(t, resolver.CheckStorageState(ctx))
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 3, base.calls)
	})

	t.Run("InFlightResultsDoNotSurviveStateChange", func(t *testing.T) {
		// Results of resolutions that were in flight while all
		// entries were dropped because storage lost data may
		// predate the loss. They must not be inserted.
		for _, background := range []bool{false, true} {
			base, clock, state, resolver := newResolver()
			require.NoError(t, resolver.CheckStorageState(ctx))
			if background {
				for i := 0; i < 2; i++ {
					_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
					require.NoError(t, err)
				}
			}

			started, release := base.blockNextCall()
			done := make(chan struct{})
			go func() {
				if background {
					resolver.RefreshDirtyTags(ctx)
				} else {
					resolver.ResolveTag(ctx, struct{}{}, key1, nil)
				}
				close(done)
			}()
			<-started
			clock.now = clock.now.Add(time.Second)
			state.GetReplicas()[0].SetIncarnationsHash([]byte{2})
			require.NoError(t, resolver.CheckStorageState(ctx))
			release()
			<-done

			calls := base.getCalls()
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
			require.Equal(t, calls+1, base.getCalls())
		}
	})

	t.Run("InFlightResultsDoNotSurviveNoStore", func(t *testing.T) {
		// A background resolution that was in flight while the
		// tag was read in order to be updated must not insert
		// the value that is about to be replaced.
		base, _, _, resolver := newResolver()
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
		}

		started, release := base.blockNextCall()
		done := make(chan struct{})
		go func() {
			resolver.RefreshDirtyTags(ctx)
			close(done)
		}()
		<-started
		_, _, err := resolver.ResolveTag(tag.NewContextWithCacheControl(ctx, &tag.CacheControl{Bypass: true, NoStore: true}), struct{}{}, key1, nil)
		require.NoError(t, err)
		release()
		<-done

		calls := base.getCalls()
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, calls+1, base.getCalls())
	})

	t.Run("DroppedEntriesAreNotRefreshed", func(t *testing.T) {
		// Tags whose entries were dropped after being served
		// from the cache must not be inserted by the refresh.
		base, clock, state, resolver := newResolver()
		require.NoError(t, resolver.CheckStorageState(ctx))
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
		}
		clock.now = clock.now.Add(time.Second)
		state.GetReplicas()[0].SetIncarnationsHash([]byte{2})
		require.NoError(t, resolver.CheckStorageState(ctx))
		resolver.RefreshDirtyTags(ctx)
		require.Equal(t, 1, base.getCalls())

		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 2, base.getCalls())
	})

	t.Run("ZeroRefreshConcurrency", func(t *testing.T) {
		// errgroup.Group.SetLimit(0) causes Go() to block
		// indefinitely. Refreshing must still make progress.
		base := &fakeResolver{results: map[tag.Key]fakeResult{
			key1: {signedValue: value1, complete: true},
		}}
		resolver := caching.NewResolver[struct{}](
			base,
			func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error) {
				return nil, status.Error(codes.Unimplemented, "Not implemented")
			},
			&fakeClock{now: time.Unix(2000, 0)},
			/* refreshInterval = */ time.Minute,
			/* refreshConcurrency = */ 0,
			/* maximumAge = */ 10*time.Minute,
			/* maximumEntries = */ 100,
		)
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
		}
		done := make(chan struct{})
		go func() {
			resolver.RefreshDirtyTags(ctx)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("RefreshDirtyTags() did not return")
		}
		require.Equal(t, 2, base.getCalls())
	})

	t.Run("NoStore", func(t *testing.T) {
		// Reading a tag in order to update it removes the
		// entry, so that the next read goes to storage.
		base, _, _, resolver := newResolver()
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		_, _, err = resolver.ResolveTag(tag.NewContextWithCacheControl(ctx, &tag.CacheControl{Bypass: true, NoStore: true}), struct{}{}, key1, nil)
		require.NoError(t, err)
		base.results[key1] = fakeResult{signedValue: value2, complete: true}
		signedValue, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, value2, signedValue)
		require.Equal(t, 3, base.getCalls())
	})

	t.Run("RefreshEvictsNotFound", func(t *testing.T) {
		base, _, _, resolver := newResolver()
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
		}
		delete(base.results, key1)
		resolver.RefreshDirtyTags(ctx)
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, 3, base.getCalls())
	})

	t.Run("RefreshRenewsRepeatedly", func(t *testing.T) {
		// Every refresh resets the age of the entry, and
		// clears its membership of the dirty set, so that it
		// is added again when served once more.
		base, clock, _, resolver := newResolver()
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		for i := 0; i < 3; i++ {
			clock.now = clock.now.Add(6 * time.Minute)
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
			resolver.RefreshDirtyTags(ctx)
			require.Equal(t, 2+i, base.getCalls())
		}
	})

	t.Run("FailedRefresh", func(t *testing.T) {
		// If storage cannot be reached, the entry is kept, is
		// attempted again by the next refresh, and expires
		// relative to the last successful resolution.
		base, clock, _, resolver := newResolver()
		for i := 0; i < 2; i++ {
			_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
			require.NoError(t, err)
		}
		base.results[key1] = fakeResult{err: status.Error(codes.Unavailable, "Storage unavailable")}
		clock.now = clock.now.Add(5 * time.Minute)
		resolver.RefreshDirtyTags(ctx)
		resolver.RefreshDirtyTags(ctx)
		require.Equal(t, 3, base.getCalls())

		clock.now = clock.now.Add(5*time.Minute - time.Second)
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 3, base.getCalls())
		clock.now = clock.now.Add(time.Second)
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, 4, base.getCalls())
	})

	t.Run("StorageStateUnavailable", func(t *testing.T) {
		base := &fakeResolver{results: map[tag.Key]fakeResult{
			key1: {signedValue: value1, complete: true},
		}}
		resolver := caching.NewResolver[struct{}](
			base,
			func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error) {
				return nil, status.Error(codes.Unavailable, "Storage unavailable")
			},
			&fakeClock{now: time.Unix(2000, 0)},
			/* refreshInterval = */ time.Minute,
			/* refreshConcurrency = */ 4,
			/* maximumAge = */ 10*time.Minute,
			/* maximumEntries = */ 100,
		)
		_, _, err := resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, codes.Unavailable, status.Code(resolver.CheckStorageState(ctx)))
		_, _, err = resolver.ResolveTag(ctx, struct{}{}, key1, nil)
		require.NoError(t, err)
		require.Equal(t, 2, base.getCalls())
	})
}
