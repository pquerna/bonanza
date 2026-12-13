package object_test

import (
	"context"
	"strings"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

func TestWatermark(t *testing.T) {
	ctrl := gomock.NewController(t)

	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1700001000, 0)).AnyTimes()
	// The callback for invalidating leases may acquire locks that are
	// also held while reading the last incarnations hash to persist
	// it. Calling GetLastIncarnationsHash() from within the callback
	// should therefore not deadlock. It should still return the old
	// value, as invalidation has not completed yet.
	invalidations := 0
	var hashesDuringInvalidation [][]byte
	var w *object.Watermark
	w = object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash1"), func() {
		invalidations++
		hashesDuringInvalidation = append(hashesDuringInvalidation, w.GetLastIncarnationsHash())
	})
	require.Equal(t, []byte("incarnation"), w.GetIncarnation())
	require.Equal(t, []byte("hash1"), w.GetLastIncarnationsHash())

	leaseValidationContext := func(watermark, obtainedAt int64, incarnationsHash string) *object_pb.LeaseValidationContext {
		m := object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			IncarnationsHash:    []byte(incarnationsHash),
			ExpectedIncarnation: []byte("incarnation"),
		}.Build()
		if watermark != 0 {
			m.GetWatermark().SetWatermark(&timestamppb.Timestamp{Seconds: watermark})
		}
		return m
	}

	// Initially no watermark is known.
	require.True(t, w.Get().IsZero())

	// The watermark can be raised, but never lowered.
	w.Raise(time.Unix(1700000100, 0))
	require.Equal(t, time.Unix(1700000100, 0), w.Get())
	w.Raise(time.Unix(1700000050, 0))
	require.Equal(t, time.Unix(1700000100, 0), w.Get())
	require.NoError(t, w.ProcessLeaseValidationContext(leaseValidationContext(1700000200, 1700000970, "hash1")))
	require.Equal(t, time.Unix(1700000200, 0), w.Get())

	// Absent watermarks are ignored.
	require.NoError(t, w.ProcessLeaseValidationContext(leaseValidationContext(0, 1700000970, "hash1")))
	require.Equal(t, time.Unix(1700000200, 0), w.Get())

	// Values in the future, caused by clock skew between servers,
	// are capped to the current time. This prevents them from
	// remaining in effect after clock skew has been resolved.
	invalidations2 := 0
	w2 := object.NewWatermark(clock, time.Minute, []byte("incarnation"), nil, func() { invalidations2++ })
	w2.Raise(time.Unix(1700009000, 0))
	require.Equal(t, time.Unix(1700001000, 0), w2.Get())

	// Requests are required to provide a lease validation context.
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "No lease validation context provided"), w.ProcessLeaseValidationContext(nil))

	// Requests intended for another incarnation of the storage
	// server should be rejected.
	m := leaseValidationContext(1700000500, 1700000970, "hash2")
	m.SetExpectedIncarnation([]byte("other"))
	testutil.RequireEqualStatus(t, status.Error(codes.FailedPrecondition, "Request was intended for incarnation 6f74686572 of the storage server, while its current incarnation is 696e6361726e6174696f6e"), w.ProcessLeaseValidationContext(m))

	// Invalid values are rejected. The message of the error
	// returned by the Protobuf library is intentionally unstable,
	// so only check our own prefix.
	m = leaseValidationContext(1700000500, 1700000970, "hash2")
	m.GetWatermark().ClearObtainedAt()
	err := w.ProcessLeaseValidationContext(m)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.True(t, strings.HasPrefix(status.Convert(err).Message(), "Invalid time at which the watermark was obtained: "))

	// Watermarks that were obtained too long ago are rejected, as
	// data may have been lost in the meantime.
	testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Watermark of the cluster was obtained 1m1s ago, which exceeds the maximum permitted age of 1m0s, meaning data may have been lost in the meantime"), w.ProcessLeaseValidationContext(leaseValidationContext(1700000500, 1700000939, "hash2")))

	// None of the requests so far should have caused leases to be
	// invalidated, nor should the rejected requests have affected
	// the watermark or the last incarnations hash.
	require.Equal(t, 0, invalidations)
	require.Equal(t, time.Unix(1700000200, 0), w.Get())
	require.Equal(t, []byte("hash1"), w.GetLastIncarnationsHash())

	// If the incarnations hash changes, leases of all objects stored
	// by the storage server should be invalidated, as objects
	// referenced by them may have been lost. This is done by raising
	// the storage server's own watermark, as that is reported
	// through GetWatermark() and propagated to all other storage
	// servers. The watermark of the cluster is unaffected.
	require.NoError(t, w.ProcessLeaseValidationContext(leaseValidationContext(1700000300, 1700000970, "hash2")))
	require.Equal(t, 1, invalidations)
	require.Equal(t, [][]byte{[]byte("hash1")}, hashesDuringInvalidation)
	require.Equal(t, time.Unix(1700000300, 0), w.Get())
	require.Equal(t, []byte("hash2"), w.GetLastIncarnationsHash())

	// Subsequent requests providing the same incarnations hash
	// should not cause leases to be invalidated again.
	require.NoError(t, w.ProcessLeaseValidationContext(leaseValidationContext(1700000300, 1700000970, "hash2")))
	require.Equal(t, 1, invalidations)

	// The same holds for the first request received by a storage
	// server whose last incarnations hash is unknown.
	require.NoError(t, w2.ProcessLeaseValidationContext(leaseValidationContext(0, 1700000970, "hash1")))
	require.Equal(t, 1, invalidations2)

	// Calling GetLastIncarnationsHash() on a nil Watermark is
	// permitted, as it may be called during shutdown before the
	// Watermark has been created.
	var nilWatermark *object.Watermark
	require.Nil(t, nilWatermark.GetLastIncarnationsHash())
}

// fakeLeaseValidationContextSource is a LeaseValidationContextSource
// that hands out lease validation contexts with increasing expected
// incarnations, and records reports of mismatches.
type fakeLeaseValidationContextSource struct {
	incarnation byte
	reported    [][]byte
}

func (s *fakeLeaseValidationContextSource) GetLeaseValidationContext(ctx context.Context) (*object_pb.LeaseValidationContext, error) {
	return object_pb.LeaseValidationContext_builder{
		ExpectedIncarnation: []byte{s.incarnation},
	}.Build(), nil
}

func (s *fakeLeaseValidationContextSource) ReportIncarnationMismatch(leaseValidationContext *object_pb.LeaseValidationContext) {
	s.reported = append(s.reported, leaseValidationContext.GetExpectedIncarnation())
	s.incarnation++
}

func TestCallWithLeaseValidationContext(t *testing.T) {
	ctx := context.Background()

	t.Run("NoSource", func(t *testing.T) {
		// Without a source, the call should be performed once
		// without a lease validation context.
		result, err := object.CallWithLeaseValidationContext(ctx, nil, func(m *object_pb.LeaseValidationContext) (int, error) {
			require.Nil(t, m)
			return 42, nil
		})
		require.NoError(t, err)
		require.Equal(t, 42, result)
	})

	t.Run("RetryOnIncarnationMismatch", func(t *testing.T) {
		// Incarnation mismatches should be reported, and the
		// call should be retried with a new lease validation
		// context.
		source := &fakeLeaseValidationContextSource{}
		result, err := object.CallWithLeaseValidationContext(ctx, source, func(m *object_pb.LeaseValidationContext) (int, error) {
			if m.GetExpectedIncarnation()[0] < 2 {
				return 0, status.Error(codes.FailedPrecondition, "Incarnation mismatch")
			}
			return int(m.GetExpectedIncarnation()[0]), nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, result)
		require.Equal(t, [][]byte{{0}, {1}}, source.reported)
	})

	t.Run("RetriesExhausted", func(t *testing.T) {
		// The number of retries should be bounded.
		source := &fakeLeaseValidationContextSource{}
		calls := 0
		_, err := object.CallWithLeaseValidationContext(ctx, source, func(m *object_pb.LeaseValidationContext) (int, error) {
			calls++
			return 0, status.Error(codes.FailedPrecondition, "Incarnation mismatch")
		})
		testutil.RequireEqualStatus(t, status.Error(codes.FailedPrecondition, "Incarnation mismatch"), err)
		require.Equal(t, 4, calls)
	})

	t.Run("OtherError", func(t *testing.T) {
		// Other errors should not cause retries.
		source := &fakeLeaseValidationContextSource{}
		_, err := object.CallWithLeaseValidationContext(ctx, source, func(m *object_pb.LeaseValidationContext) (int, error) {
			return 0, status.Error(codes.Unavailable, "Server offline")
		})
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Server offline"), err)
		require.Empty(t, source.reported)
	})
}

// fakeFrontend is a LeaseValidationContextSource that mimics a storage
// frontend: it hands out lease validation contexts based on the view
// of the cluster it obtained when it last polled, and polls again when
// a storage server reports a mismatch.
type fakeFrontend struct {
	cluster *fakeCluster
	// Whether to omit expected_incarnation_obtained_at, like
	// storage frontends that predate it.
	legacy bool
	// If set, the incarnations hash this storage frontend observes
	// when polling, as opposed to the one of the cluster.
	observedIncarnationsHash []byte

	incarnationsHash []byte
	obtainedAt       time.Time
	polls            int
}

// fakeCluster contains the actual state of the cluster, and the time
// according to the clocks of all storage servers.
type fakeCluster struct {
	incarnationsHash []byte
	now              time.Time
}

func (f *fakeFrontend) poll() {
	f.incarnationsHash = f.cluster.incarnationsHash
	if f.observedIncarnationsHash != nil {
		f.incarnationsHash = f.observedIncarnationsHash
	}
	f.obtainedAt = f.cluster.now
	f.polls++
}

func (f *fakeFrontend) GetLeaseValidationContext(ctx context.Context) (*object_pb.LeaseValidationContext, error) {
	m := object_pb.LeaseValidationContext_builder{
		Watermark: object_pb.Watermark_builder{
			ObtainedAt: timestamppb.New(f.obtainedAt),
		}.Build(),
		IncarnationsHash:    f.incarnationsHash,
		ExpectedIncarnation: []byte("incarnation"),
	}.Build()
	if !f.legacy {
		m.SetExpectedIncarnationObtainedAt(timestamppb.New(f.obtainedAt))
	}
	return m, nil
}

func (f *fakeFrontend) ReportIncarnationMismatch(leaseValidationContext *object_pb.LeaseValidationContext) {
	f.poll()
}

func TestWatermarkIncarnationsHashAlternation(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	cluster := &fakeCluster{
		incarnationsHash: []byte("hash1"),
		now:              time.Unix(1700001000, 0),
	}
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return cluster.now }).AnyTimes()
	invalidations := 0
	w := object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash1"), func() { invalidations++ })

	sendRequest := func(f *fakeFrontend) {
		_, err := object.CallWithLeaseValidationContext(ctx, f, func(m *object_pb.LeaseValidationContext) (struct{}, error) {
			return struct{}{}, w.ProcessLeaseValidationContext(m)
		})
		require.NoError(t, err)
	}

	// Two storage frontends poll the cluster at different points
	// in time.
	frontend1 := &fakeFrontend{cluster: cluster}
	frontend2 := &fakeFrontend{cluster: cluster}
	cluster.now = time.Unix(1700001010, 0)
	frontend1.poll()
	cluster.now = time.Unix(1700001015, 0)
	frontend2.poll()
	sendRequest(frontend1)
	sendRequest(frontend2)
	require.Equal(t, 0, invalidations)

	// Another storage server restarts uncleanly, causing its
	// incarnation to change. The first storage frontend observes
	// this, while the second one only does so the next time it
	// polls. Leases need to be invalidated, as data may have been
	// lost.
	cluster.now = time.Unix(1700001020, 0)
	cluster.incarnationsHash = []byte("hash2")
	frontend1.poll()
	cluster.now = time.Unix(1700001021, 0)
	sendRequest(frontend1)
	require.Equal(t, 1, invalidations)

	// Requests from both storage frontends arrive alternately. The
	// second storage frontend should not cause leases to be
	// invalidated again. It should be asked to poll again, after
	// which it provides the new incarnations hash.
	for i := 0; i < 10; i++ {
		cluster.now = cluster.now.Add(100 * time.Millisecond)
		sendRequest(frontend2)
		sendRequest(frontend1)
	}
	require.Equal(t, 1, invalidations)
	require.Equal(t, 2, frontend1.polls)
	require.Equal(t, 2, frontend2.polls)
	require.Equal(t, []byte("hash2"), w.GetLastIncarnationsHash())

	// A genuine change that is only observed by the second storage
	// frontend should still cause leases to be invalidated. The
	// first storage frontend is then asked to poll again.
	cluster.now = time.Unix(1700001030, 0)
	cluster.incarnationsHash = []byte("hash3")
	frontend2.poll()
	cluster.now = time.Unix(1700001031, 0)
	sendRequest(frontend2)
	require.Equal(t, 2, invalidations)
	sendRequest(frontend1)
	require.Equal(t, 2, invalidations)
	require.Equal(t, 3, frontend1.polls)
	require.Equal(t, []byte("hash3"), w.GetLastIncarnationsHash())

	// If the incarnations hash reverts to a previous value (e.g.,
	// because a change to the layout of the key space is rolled
	// back), leases should be invalidated, as the storage
	// frontends observed this after the last change.
	cluster.now = time.Unix(1700001040, 0)
	cluster.incarnationsHash = []byte("hash2")
	frontend1.poll()
	cluster.now = time.Unix(1700001041, 0)
	sendRequest(frontend1)
	require.Equal(t, 3, invalidations)
	require.Equal(t, []byte("hash2"), w.GetLastIncarnationsHash())

	// If two storage frontends observe different incarnations
	// after the last change (e.g., because two instances of a
	// storage server are online during a rolling upgrade), leases
	// should be invalidated every time the incarnations hash
	// changes, as objects uploaded to one of the instances may not
	// be present on the other. Polling again doesn't change this.
	cluster.now = time.Unix(1700001050, 0)
	frontend1.observedIncarnationsHash = []byte("hashA")
	frontend1.poll()
	frontend2.observedIncarnationsHash = []byte("hashB")
	frontend2.poll()
	cluster.now = time.Unix(1700001051, 0)
	sendRequest(frontend1)
	sendRequest(frontend2)
	sendRequest(frontend1)
	require.Equal(t, 6, invalidations)

	// Storage frontends that don't provide the time at which they
	// obtained the incarnation always cause leases to be
	// invalidated if the incarnations hash changes.
	legacyFrontend := &fakeFrontend{cluster: cluster, legacy: true}
	legacyFrontend.incarnationsHash, legacyFrontend.obtainedAt = []byte("hashB"), time.Unix(1700001030, 0)
	sendRequest(legacyFrontend)
	require.Equal(t, 7, invalidations)
	require.Equal(t, 0, legacyFrontend.polls)

	// If the clock of the storage server was stepped back since
	// the incarnations hash last changed, it cannot determine
	// whether storage frontends obtained their view before the
	// change. Leases should then be invalidated as before.
	cluster.now = time.Unix(1700001045, 0)
	frontend1.incarnationsHash, frontend1.obtainedAt = []byte("hashA"), time.Unix(1700001044, 0)
	sendRequest(frontend1)
	require.Equal(t, 8, invalidations)
	require.Equal(t, []byte("hashA"), w.GetLastIncarnationsHash())
}

func TestWatermarkIncarnationsHashViewOrdering(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	cluster := &fakeCluster{
		incarnationsHash: []byte("hash1"),
		now:              time.Unix(1700001000, 0),
	}
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return cluster.now }).AnyTimes()
	invalidations := 0
	w := object.NewWatermark(clock, time.Minute, []byte("incarnation"), []byte("hash1"), func() { invalidations++ })
	sendRequest := func(f *fakeFrontend) {
		_, err := object.CallWithLeaseValidationContext(ctx, f, func(m *object_pb.LeaseValidationContext) (struct{}, error) {
			return struct{}{}, w.ProcessLeaseValidationContext(m)
		})
		require.NoError(t, err)
	}

	// The first storage frontend observes a change, after which
	// another storage server restarts uncleanly. The second storage
	// frontend observes both changes. Even though the request of
	// the first storage frontend arrives first, the request of the
	// second storage frontend should cause leases to be invalidated
	// immediately, as its view of the cluster is newer.
	frontend1 := &fakeFrontend{cluster: cluster}
	frontend2 := &fakeFrontend{cluster: cluster}
	cluster.incarnationsHash = []byte("hash2")
	cluster.now = time.Unix(1700001010, 0)
	frontend1.poll()
	cluster.incarnationsHash = []byte("hash3")
	cluster.now = time.Unix(1700001012, 0)
	frontend2.poll()
	cluster.now = time.Unix(1700001013, 0)
	sendRequest(frontend1)
	require.Equal(t, 1, invalidations)
	sendRequest(frontend2)
	require.Equal(t, 2, invalidations)
	require.Equal(t, 1, frontend2.polls)
	require.Equal(t, []byte("hash3"), w.GetLastIncarnationsHash())

	// The first storage frontend is asked to poll again.
	sendRequest(frontend1)
	require.Equal(t, 2, invalidations)
	require.Equal(t, 2, frontend1.polls)

	// If the second storage frontend obtained the incarnation of
	// this storage server slightly earlier than the first one, but
	// obtained a newer incarnation of another storage server, its
	// view is rejected. Leases are invalidated once its request is
	// retried after polling again.
	frontend2.incarnationsHash, frontend2.obtainedAt = []byte("hash5"), time.Unix(1700001019, 0)
	frontend1.incarnationsHash, frontend1.obtainedAt = []byte("hash4"), time.Unix(1700001020, 0)
	cluster.incarnationsHash = []byte("hash5")
	cluster.now = time.Unix(1700001021, 0)
	sendRequest(frontend1)
	require.Equal(t, 3, invalidations)
	sendRequest(frontend2)
	require.Equal(t, 4, invalidations)
	require.Equal(t, 2, frontend2.polls)
	require.Equal(t, []byte("hash5"), w.GetLastIncarnationsHash())
}

func TestWatermarkIncarnationsHashClockSteppedBack(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	cluster := &fakeCluster{
		incarnationsHash: []byte("hash2"),
		now:              time.Unix(1700001000, 0),
	}
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().DoAndReturn(func() time.Time { return cluster.now }).AnyTimes()
	invalidations := 0
	w := object.NewWatermark(clock, time.Hour, []byte("incarnation"), []byte("hash1"), func() { invalidations++ })
	frontend := &fakeFrontend{cluster: cluster}
	sendRequest := func() {
		_, err := object.CallWithLeaseValidationContext(ctx, frontend, func(m *object_pb.LeaseValidationContext) (struct{}, error) {
			return struct{}{}, w.ProcessLeaseValidationContext(m)
		})
		require.NoError(t, err)
	}

	cluster.now = time.Unix(1700001001, 0)
	frontend.poll()
	cluster.now = time.Unix(1700001002, 0)
	sendRequest()
	require.Equal(t, 1, invalidations)

	// The clock is stepped back by ten minutes. A storage frontend
	// then observes a change. As this storage server can't
	// determine whether the view of the storage frontend is
	// outdated, the request should be accepted, causing leases to
	// be invalidated. It should not be rejected repeatedly until
	// the clock catches up.
	cluster.now = time.Unix(1700000403, 0)
	cluster.incarnationsHash = []byte("hash3")
	frontend.poll()
	sendRequest()
	require.Equal(t, 2, invalidations)
	require.Equal(t, 2, frontend.polls)
	require.Equal(t, []byte("hash3"), w.GetLastIncarnationsHash())
}
