package grpc_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/object/grpc"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

// fakeNow provides a clock.Clock.Now() implementation whose value can
// be adjusted by tests.
type fakeNow struct {
	lock sync.Mutex
	now  time.Time
}

func (n *fakeNow) set(t time.Time) {
	n.lock.Lock()
	n.now = t
	n.lock.Unlock()
}

func (n *fakeNow) get() time.Time {
	n.lock.Lock()
	defer n.lock.Unlock()
	return n.now
}

// getIncarnationsHash computes the expected incarnations hash of a
// cluster consisting of shards "a" (weight 1) and "b" (weight 2).
func getIncarnationsHash(t *testing.T, incarnationA, incarnationB string) []byte {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(object_pb.IncarnationsHashInput_builder{
		Shards: []*object_pb.IncarnationsHashInput_Shard{
			object_pb.IncarnationsHashInput_Shard_builder{Name: "a", Weight: 1, Incarnation: []byte(incarnationA)}.Build(),
			object_pb.IncarnationsHashInput_Shard_builder{Name: "b", Weight: 2, Incarnation: []byte(incarnationB)}.Build(),
		},
	}.Build())
	require.NoError(t, err)
	hash := sha256.Sum256(data)
	return hash[:]
}

func TestWatermarkPoller(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	// Shards are provided in an order that differs from their
	// names, to ensure the incarnations hash is computed in the
	// order of the names.
	clientB := NewMockUploaderClient(ctrl)
	clientA := NewMockUploaderClient(ctrl)
	clock := NewMockClock(ctrl)
	now := fakeNow{now: time.Unix(1000, 0)}
	clock.EXPECT().Now().DoAndReturn(now.get).AnyTimes()
	poller := grpc.NewWatermarkPoller(
		[]grpc.WatermarkPollerShard{
			{Name: "b", Weight: 2, Client: clientB},
			{Name: "a", Weight: 1, Client: clientA},
		},
		clock,
		10*time.Second,
		util.DefaultErrorLogger,
	)
	sourceB := poller.GetLeaseValidationContextSource(0)
	sourceA := poller.GetLeaseValidationContextSource(1)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		poller.Run(runCtx)
		close(runDone)
	}()

	getAsync := func(source object.LeaseValidationContextSource) <-chan *object_pb.LeaseValidationContext {
		result := make(chan *object_pb.LeaseValidationContext, 1)
		go func() {
			leaseValidationContext, err := source.GetLeaseValidationContext(ctx)
			require.NoError(t, err)
			result <- leaseValidationContext
		}()
		return result
	}
	// Storage servers report the watermark and the time at which
	// it was obtained using their own clocks, which need not match
	// the clock of the storage frontend.
	getWatermarkResponse := func(watermark, obtainedAt int64, incarnation string) *object_pb.GetWatermarkResponse {
		return object_pb.GetWatermarkResponse_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: watermark},
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			Incarnation: []byte(incarnation),
		}.Build()
	}
	// Requests for polling the watermark don't contain a lease
	// validation context. Requests for announcing new
	// incarnations hashes do.
	announceRequest := func(leaseValidationContext *object_pb.LeaseValidationContext) *object_pb.GetWatermarkRequest {
		return object_pb.GetWatermarkRequest_builder{
			LeaseValidationContext: leaseValidationContext,
		}.Build()
	}
	expectGetWatermarkRequest := func(client *MockUploaderClient, request *object_pb.GetWatermarkRequest, watermark, obtainedAt int64, incarnation string, err error) {
		call := client.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, request))
		if err != nil {
			call.Return(nil, err)
		} else {
			call.Return(getWatermarkResponse(watermark, obtainedAt, incarnation), nil)
		}
	}
	expectGetWatermark := func(client *MockUploaderClient, watermark, obtainedAt int64, incarnation string, err error) {
		expectGetWatermarkRequest(client, &object_pb.GetWatermarkRequest{}, watermark, obtainedAt, incarnation, err)
	}
	// expectAnnounceBlocked expects an announcement, and only
	// returns the response once the returned channel is closed.
	expectAnnounceBlocked := func(client *MockUploaderClient, leaseValidationContext *object_pb.LeaseValidationContext, watermark, obtainedAt int64, incarnation string) chan struct{} {
		release := make(chan struct{})
		client.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, announceRequest(leaseValidationContext))).
			DoAndReturn(func(context.Context, *object_pb.GetWatermarkRequest, ...any) (*object_pb.GetWatermarkResponse, error) {
				<-release
				return getWatermarkResponse(watermark, obtainedAt, incarnation), nil
			})
		return release
	}
	expectTimer := func() (*MockTimer, chan time.Time, <-chan struct{}) {
		timer := NewMockTimer(ctrl)
		timerChannel := make(chan time.Time)
		timerCreated := make(chan struct{})
		clock.EXPECT().NewTimer(10 * time.Second).DoAndReturn(func(d time.Duration) (*MockTimer, <-chan time.Time) {
			close(timerCreated)
			return timer, timerChannel
		})
		return timer, timerChannel, timerCreated
	}
	// The lease validation context also contains the time at which
	// the expected incarnation was obtained, according to the
	// clock of the storage server to which the request is sent.
	leaseValidationContext := func(watermark, obtainedAt int64, incarnationsHash []byte, expectedIncarnation string, expectedIncarnationObtainedAt int64) *object_pb.LeaseValidationContext {
		return object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: watermark},
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			IncarnationsHash:              incarnationsHash,
			ExpectedIncarnation:           []byte(expectedIncarnation),
			ExpectedIncarnationObtainedAt: &timestamppb.Timestamp{Seconds: expectedIncarnationObtainedAt},
		}.Build()
	}
	requireWaiting := func(result <-chan *object_pb.LeaseValidationContext) {
		select {
		case <-result:
			t.Fatal("Request should have waited for polling to complete")
		case <-time.After(100 * time.Millisecond):
		}
	}
	unavailable := status.Error(codes.Unavailable, "Server offline")
	hash1 := getIncarnationsHash(t, "a1", "b1")

	// No polling should take place until a request needs the
	// watermark. As no watermarks are known, the first request must
	// wait for polling to complete.
	//
	// As no incarnations hash has been announced yet, it should be
	// announced to all storage servers, providing the highest
	// watermark and the time at which the oldest of them was
	// obtained. Each storage server should be provided its own
	// incarnation. The request must wait until all storage servers
	// have processed the announcement.
	expectGetWatermark(clientB, 900, 1000, "b1", nil)
	expectGetWatermark(clientA, 950, 1001, "a1", nil)
	releaseAnnounceB := expectAnnounceBlocked(clientB, leaseValidationContext(950, 1000, hash1, "b1", 1000), 905, 1002, "b1")
	expectGetWatermarkRequest(clientA, announceRequest(leaseValidationContext(950, 1000, hash1, "a1", 1001)), 955, 1003, "a1", nil)
	_, timerChannel1, timerCreated1 := expectTimer()
	result := getAsync(sourceB)
	requireWaiting(result)
	close(releaseAnnounceB)

	// The watermark of the replica should be based on the
	// watermarks returned while announcing, as those account for
	// leases being invalidated.
	testutil.RequireEqualProto(t, leaseValidationContext(955, 1002, hash1, "b1", 1002), <-result)
	<-timerCreated1

	// While the watermarks are recent, requests should not wait.
	// As this marks the watermark as being used, another round of
	// polling should take place once the timer expires. The
	// expected incarnation depends on the storage server to which
	// the request is sent.
	now.set(time.Unix(1005, 0))
	leaseValidationContextA := <-getAsync(sourceA)
	testutil.RequireEqualProto(t, leaseValidationContext(955, 1002, hash1, "a1", 1003), leaseValidationContextA)

	// Until the watermarks are polled again, the same message
	// should be returned, so that callers can detect that requests
	// may share it.
	require.Same(t, leaseValidationContextA, <-getAsync(sourceA))

	// If the watermark of a storage server cannot be obtained,
	// the one obtained previously continues to be used. The time
	// at which the watermark of the replica was obtained should
	// reflect this. As the incarnations hash did not change, it
	// should not be announced again.
	expectGetWatermark(clientB, 960, 1010, "b1", nil)
	expectGetWatermark(clientA, 0, 0, "", unavailable)
	_, timerChannel2, timerCreated2 := expectTimer()
	now.set(time.Unix(1010, 0))
	timerChannel1 <- time.Unix(1010, 0)
	<-timerCreated2

	now.set(time.Unix(1015, 0))
	testutil.RequireEqualProto(t, leaseValidationContext(960, 1003, hash1, "b1", 1010), <-getAsync(sourceB))

	// Once the watermark becomes outdated, requests wait for the
	// next round of polling. Even if polling fails, they should
	// eventually be released, providing the outdated watermark.
	// Storage servers reject it if it's too old.
	expectGetWatermark(clientB, 0, 0, "", unavailable)
	expectGetWatermark(clientA, 0, 0, "", unavailable)
	_, timerChannel3, timerCreated3 := expectTimer()
	now.set(time.Unix(1020, 0))
	timerChannel2 <- time.Unix(1020, 0)
	<-timerCreated3

	now.set(time.Unix(1025, 0))
	result = getAsync(sourceB)
	expectGetWatermark(clientB, 970, 1030, "b1", nil)
	expectGetWatermark(clientA, 0, 0, "", unavailable)
	_, timerChannel4, timerCreated4 := expectTimer()
	now.set(time.Unix(1030, 0))
	timerChannel3 <- time.Unix(1030, 0)
	testutil.RequireEqualProto(t, leaseValidationContext(970, 1003, hash1, "b1", 1030), <-result)
	<-timerCreated4

	// No requests were sent during the last interval. Polling
	// should stop once the timer expires.
	now.set(time.Unix(1040, 0))
	timerChannel4 <- time.Unix(1040, 0)

	// After a long period of inactivity, the next request must
	// wait for polling to resume and complete, as opposed to
	// returning the outdated watermark. The incarnation of one of
	// the storage servers changed in the meantime, which should
	// cause the incarnations hash to change and be announced.
	now.set(time.Unix(2000, 0))
	releasePoll := make(chan struct{})
	clientB.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, &object_pb.GetWatermarkRequest{})).
		DoAndReturn(func(context.Context, *object_pb.GetWatermarkRequest, ...any) (*object_pb.GetWatermarkResponse, error) {
			<-releasePoll
			return getWatermarkResponse(1500, 2000, "b2"), nil
		})
	expectGetWatermark(clientA, 1600, 2001, "a1", nil)
	hash2 := getIncarnationsHash(t, "a1", "b2")
	expectGetWatermarkRequest(clientB, announceRequest(leaseValidationContext(1600, 2000, hash2, "b2", 2000)), 1700, 2004, "b2", nil)
	expectGetWatermarkRequest(clientA, announceRequest(leaseValidationContext(1600, 2000, hash2, "a1", 2001)), 1650, 2005, "a1", nil)
	timer5, _, timerCreated5 := expectTimer()
	result = getAsync(sourceB)
	requireWaiting(result)
	close(releasePoll)
	testutil.RequireEqualProto(t, leaseValidationContext(1700, 2004, hash2, "b2", 2004), <-result)
	<-timerCreated5

	// If a storage server reports that its incarnation differs
	// from the one that was expected, polling should take place
	// immediately. Requests sent to that storage server should
	// wait for it to complete, while requests sent to other
	// storage servers may continue to use the information that was
	// published previously, even if polling of the other storage
	// servers already completed.
	timer5.EXPECT().Stop().Return(true)
	releasePoll = make(chan struct{})
	clientB.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, &object_pb.GetWatermarkRequest{})).
		DoAndReturn(func(context.Context, *object_pb.GetWatermarkRequest, ...any) (*object_pb.GetWatermarkResponse, error) {
			<-releasePoll
			return getWatermarkResponse(1500, 2006, "b3"), nil
		})
	aPolled := make(chan struct{})
	clientA.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, &object_pb.GetWatermarkRequest{})).
		DoAndReturn(func(context.Context, *object_pb.GetWatermarkRequest, ...any) (*object_pb.GetWatermarkResponse, error) {
			close(aPolled)
			return getWatermarkResponse(1650, 2007, "a1"), nil
		})
	hash3 := getIncarnationsHash(t, "a1", "b3")
	releaseAnnounceB = expectAnnounceBlocked(clientB, leaseValidationContext(1650, 2006, hash3, "b3", 2006), 1800, 2008, "b3")
	expectGetWatermarkRequest(clientA, announceRequest(leaseValidationContext(1650, 2006, hash3, "a1", 2007)), 1660, 2009, "a1", nil)
	timer6, _, timerCreated6 := expectTimer()
	now.set(time.Unix(2002, 0))
	sourceB.ReportIncarnationMismatch(leaseValidationContext(1700, 2004, hash2, "b2", 2004))
	result = getAsync(sourceB)
	<-aPolled
	testutil.RequireEqualProto(t, leaseValidationContext(1700, 2004, hash2, "a1", 2005), <-getAsync(sourceA))
	requireWaiting(result)

	// Reporting a mismatch for an incarnation that is already
	// being refreshed should not cause any additional polling.
	sourceB.ReportIncarnationMismatch(leaseValidationContext(1700, 2004, hash2, "b2", 2004))

	// Requests should continue to use the information that was
	// published previously while the new incarnations hash is
	// being announced.
	close(releasePoll)
	requireWaiting(result)
	testutil.RequireEqualProto(t, leaseValidationContext(1700, 2004, hash2, "a1", 2005), <-getAsync(sourceA))
	close(releaseAnnounceB)
	testutil.RequireEqualProto(t, leaseValidationContext(1800, 2008, hash3, "b3", 2008), <-result)
	<-timerCreated6
	testutil.RequireEqualProto(t, leaseValidationContext(1800, 2008, hash3, "a1", 2009), <-getAsync(sourceA))

	// Reports of mismatches for incarnations that have already
	// been refreshed should be ignored.
	sourceB.ReportIncarnationMismatch(leaseValidationContext(1700, 2004, hash2, "b2", 2004))
	testutil.RequireEqualProto(t, leaseValidationContext(1800, 2008, hash3, "b3", 2008), <-getAsync(sourceB))

	// Requests that wait for polling to complete should respect
	// cancellation of their context.
	now.set(time.Unix(3000, 0))
	canceledCtx, cancelRequest := context.WithCancel(ctx)
	cancelRequest()
	_, err := sourceA.GetLeaseValidationContext(canceledCtx)
	testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), err)

	// Stopping the poller should not cause any further polling.
	timer6.EXPECT().Stop().Return(true)
	cancel()
	<-runDone
}

func TestWatermarkPollerNeverObtained(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	client := NewMockUploaderClient(ctrl)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0)).AnyTimes()
	poller := grpc.NewWatermarkPoller(
		[]grpc.WatermarkPollerShard{
			{Name: "a", Weight: 1, Client: client},
		},
		clock,
		10*time.Second,
		util.DefaultErrorLogger,
	)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		poller.Run(runCtx)
		close(runDone)
	}()

	// If the watermark of a storage server has never been
	// obtained, no watermark of the replica can be provided.
	timer := NewMockTimer(ctrl)
	// No announcement should be sent either.
	client.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, &object_pb.GetWatermarkRequest{})).
		Return(nil, status.Error(codes.Unavailable, "Server offline"))
	clock.EXPECT().NewTimer(10*time.Second).Return(timer, make(chan time.Time))
	_, err := poller.GetLeaseValidationContextSource(0).GetLeaseValidationContext(ctx)
	testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Watermarks of one or more storage servers have not been obtained yet"), err)

	timer.EXPECT().Stop().Return(true)
	cancel()
	<-runDone
}

func TestWatermarkPollerAnnounceFailures(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	client := NewMockUploaderClient(ctrl)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0)).AnyTimes()
	poller := grpc.NewWatermarkPoller(
		[]grpc.WatermarkPollerShard{
			{Name: "a", Weight: 1, Client: client},
		},
		clock,
		10*time.Second,
		util.DefaultErrorLogger,
	)
	source := poller.GetLeaseValidationContextSource(0)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		poller.Run(runCtx)
		close(runDone)
	}()

	getIncarnationsHash := func(incarnation string) []byte {
		data, err := proto.MarshalOptions{Deterministic: true}.Marshal(object_pb.IncarnationsHashInput_builder{
			Shards: []*object_pb.IncarnationsHashInput_Shard{
				object_pb.IncarnationsHashInput_Shard_builder{Name: "a", Weight: 1, Incarnation: []byte(incarnation)}.Build(),
			},
		}.Build())
		require.NoError(t, err)
		hash := sha256.Sum256(data)
		return hash[:]
	}
	leaseValidationContext := func(watermark, obtainedAt int64, incarnation string) *object_pb.LeaseValidationContext {
		return object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: watermark},
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			IncarnationsHash:              getIncarnationsHash(incarnation),
			ExpectedIncarnation:           []byte(incarnation),
			ExpectedIncarnationObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
		}.Build()
	}
	expect := func(request *object_pb.GetWatermarkRequest, watermark, obtainedAt int64, incarnation string, err error) *gomock.Call {
		call := client.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, request))
		if err != nil {
			return call.Return(nil, err)
		}
		return call.Return(object_pb.GetWatermarkResponse_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: watermark},
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			Incarnation: []byte(incarnation),
		}.Build(), nil)
	}
	expectPoll := func(watermark, obtainedAt int64, incarnation string) *gomock.Call {
		return expect(&object_pb.GetWatermarkRequest{}, watermark, obtainedAt, incarnation, nil)
	}
	expectAnnounce := func(leaseValidationContext *object_pb.LeaseValidationContext, watermark, obtainedAt int64, incarnation string, err error) *gomock.Call {
		return expect(object_pb.GetWatermarkRequest_builder{
			LeaseValidationContext: leaseValidationContext,
		}.Build(), watermark, obtainedAt, incarnation, err)
	}
	// Polling completes right before the timer is created.
	expectTimer := func() (*MockTimer, chan time.Time, <-chan struct{}) {
		timer := NewMockTimer(ctrl)
		timerChannel := make(chan time.Time)
		timerCreated := make(chan struct{})
		clock.EXPECT().NewTimer(10 * time.Second).DoAndReturn(func(d time.Duration) (*MockTimer, <-chan time.Time) {
			close(timerCreated)
			return timer, timerChannel
		})
		return timer, timerChannel, timerCreated
	}
	// Requests also mark the watermark as being used, so that
	// polling continues once the timer expires.
	get := func() *object_pb.LeaseValidationContext {
		m, err := source.GetLeaseValidationContext(ctx)
		require.NoError(t, err)
		return m
	}
	failedPrecondition := status.Error(codes.FailedPrecondition, "Incarnation changed")

	// If the incarnation of the storage server changes between
	// obtaining it and announcing the resulting incarnations hash,
	// polling should start over. This should also be done for
	// storage servers that ignore the announcement, but report
	// another incarnation.
	gomock.InOrder(
		expectPoll(900, 990, "a1"),
		expectAnnounce(leaseValidationContext(900, 990, "a1"), 0, 0, "", failedPrecondition),
		expectPoll(900, 991, "a2"),
		expectAnnounce(leaseValidationContext(900, 991, "a2"), 910, 992, "a3", nil),
		expectPoll(910, 993, "a3"),
		expectAnnounce(leaseValidationContext(910, 993, "a3"), 920, 994, "a3", nil),
	)
	_, timerChannel1, timerCreated1 := expectTimer()
	testutil.RequireEqualProto(t, leaseValidationContext(920, 994, "a3"), get())
	<-timerCreated1
	testutil.RequireEqualProto(t, leaseValidationContext(920, 994, "a3"), get())

	// If the incarnation keeps on changing, polling should only
	// start over a bounded number of times. The results of the
	// last attempt should be published, without announcing them.
	calls := []any{}
	for i := 0; i <= object.MaximumIncarnationMismatchRetries; i++ {
		calls = append(calls,
			expectPoll(930, 1000, "a4"),
			expectAnnounce(leaseValidationContext(930, 1000, "a4"), 0, 0, "", failedPrecondition))
	}
	gomock.InOrder(calls...)
	_, timerChannel2, timerCreated2 := expectTimer()
	timerChannel1 <- time.Unix(1000, 0)
	<-timerCreated2
	testutil.RequireEqualProto(t, leaseValidationContext(930, 1000, "a4"), get())

	// If announcing fails for other reasons, the results of
	// polling should be published as well. The incarnations hash
	// should be announced again during the next poll.
	gomock.InOrder(
		expectPoll(940, 1000, "a5"),
		expectAnnounce(leaseValidationContext(940, 1000, "a5"), 0, 0, "", status.Error(codes.Unavailable, "Server offline")),
	)
	_, timerChannel3, timerCreated3 := expectTimer()
	timerChannel2 <- time.Unix(1000, 0)
	<-timerCreated3
	testutil.RequireEqualProto(t, leaseValidationContext(940, 1000, "a5"), get())

	gomock.InOrder(
		expectPoll(950, 1000, "a5"),
		expectAnnounce(leaseValidationContext(950, 1000, "a5"), 960, 1000, "a5", nil),
	)
	_, timerChannel4, timerCreated4 := expectTimer()
	timerChannel3 <- time.Unix(1000, 0)
	<-timerCreated4
	testutil.RequireEqualProto(t, leaseValidationContext(960, 1000, "a5"), get())

	// Once announced, subsequent polls should not announce the
	// incarnations hash again.
	expectPoll(970, 1000, "a5")
	timer5, _, timerCreated5 := expectTimer()
	timerChannel4 <- time.Unix(1000, 0)
	<-timerCreated5
	testutil.RequireEqualProto(t, leaseValidationContext(970, 1000, "a5"), get())

	timer5.EXPECT().Stop().Return(true)
	cancel()
	<-runDone
}

func TestWatermarkPollerAnnounceTwoShards(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	clientB := NewMockUploaderClient(ctrl)
	clientA := NewMockUploaderClient(ctrl)
	clock := NewMockClock(ctrl)
	clock.EXPECT().Now().Return(time.Unix(1000, 0)).AnyTimes()
	poller := grpc.NewWatermarkPoller(
		[]grpc.WatermarkPollerShard{
			{Name: "b", Weight: 2, Client: clientB},
			{Name: "a", Weight: 1, Client: clientA},
		},
		clock,
		10*time.Second,
		util.DefaultErrorLogger,
	)
	sourceB := poller.GetLeaseValidationContextSource(0)
	sourceA := poller.GetLeaseValidationContextSource(1)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		poller.Run(runCtx)
		close(runDone)
	}()

	leaseValidationContext := func(watermark, obtainedAt int64, incarnationsHash []byte, expectedIncarnation string, expectedIncarnationObtainedAt int64) *object_pb.LeaseValidationContext {
		return object_pb.LeaseValidationContext_builder{
			Watermark: object_pb.Watermark_builder{
				Watermark:  &timestamppb.Timestamp{Seconds: watermark},
				ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
			}.Build(),
			IncarnationsHash:              incarnationsHash,
			ExpectedIncarnation:           []byte(expectedIncarnation),
			ExpectedIncarnationObtainedAt: &timestamppb.Timestamp{Seconds: expectedIncarnationObtainedAt},
		}.Build()
	}
	expect := func(client *MockUploaderClient, request *object_pb.GetWatermarkRequest, watermark, obtainedAt int64, incarnation string, err error) {
		call := client.EXPECT().GetWatermark(gomock.Any(), testutil.EqProto(t, request))
		if err != nil {
			call.Return(nil, err)
		} else {
			call.Return(object_pb.GetWatermarkResponse_builder{
				Watermark: object_pb.Watermark_builder{
					Watermark:  &timestamppb.Timestamp{Seconds: watermark},
					ObtainedAt: &timestamppb.Timestamp{Seconds: obtainedAt},
				}.Build(),
				Incarnation: []byte(incarnation),
			}.Build(), nil)
		}
	}
	expectPoll := func(client *MockUploaderClient, watermark, obtainedAt int64, incarnation string, err error) {
		expect(client, &object_pb.GetWatermarkRequest{}, watermark, obtainedAt, incarnation, err)
	}
	expectAnnounce := func(client *MockUploaderClient, leaseValidationContext *object_pb.LeaseValidationContext, watermark, obtainedAt int64, incarnation string, err error) {
		expect(client, object_pb.GetWatermarkRequest_builder{
			LeaseValidationContext: leaseValidationContext,
		}.Build(), watermark, obtainedAt, incarnation, err)
	}
	// Polling completes right before the timer is created.
	expectTimer := func() (*MockTimer, chan time.Time, <-chan struct{}) {
		timer := NewMockTimer(ctrl)
		timerChannel := make(chan time.Time)
		timerCreated := make(chan struct{})
		clock.EXPECT().NewTimer(10 * time.Second).DoAndReturn(func(d time.Duration) (*MockTimer, <-chan time.Time) {
			close(timerCreated)
			return timer, timerChannel
		})
		return timer, timerChannel, timerCreated
	}
	// Requests also mark the watermark as being used, so that
	// polling continues once the timer expires.
	get := func(source object.LeaseValidationContextSource) *object_pb.LeaseValidationContext {
		m, err := source.GetLeaseValidationContext(ctx)
		require.NoError(t, err)
		return m
	}
	unavailable := status.Error(codes.Unavailable, "Server offline")
	hash1 := getIncarnationsHash(t, "a1", "b1")
	hash2 := getIncarnationsHash(t, "a2", "b1")

	// If announcing succeeds on one storage server, but fails on
	// another, the watermark returned by the former should be
	// used, while the one obtained by polling the latter should
	// continue to be used.
	expectPoll(clientB, 900, 990, "b1", nil)
	expectPoll(clientA, 950, 991, "a1", nil)
	expectAnnounce(clientB, leaseValidationContext(950, 990, hash1, "b1", 990), 960, 992, "b1", nil)
	expectAnnounce(clientA, leaseValidationContext(950, 990, hash1, "a1", 991), 0, 0, "", unavailable)
	_, timerChannel1, timerCreated1 := expectTimer()
	testutil.RequireEqualProto(t, leaseValidationContext(960, 991, hash1, "b1", 992), get(sourceB))
	<-timerCreated1
	testutil.RequireEqualProto(t, leaseValidationContext(960, 991, hash1, "a1", 991), get(sourceA))

	// The next poll should announce the incarnations hash to all
	// storage servers again.
	expectPoll(clientB, 960, 993, "b1", nil)
	expectPoll(clientA, 950, 994, "a1", nil)
	expectAnnounce(clientB, leaseValidationContext(960, 993, hash1, "b1", 993), 961, 995, "b1", nil)
	expectAnnounce(clientA, leaseValidationContext(960, 993, hash1, "a1", 994), 951, 996, "a1", nil)
	_, timerChannel2, timerCreated2 := expectTimer()
	timerChannel1 <- time.Unix(1000, 0)
	<-timerCreated2
	testutil.RequireEqualProto(t, leaseValidationContext(961, 995, hash1, "a1", 996), get(sourceA))

	// If the incarnations hash changes while one of the storage
	// servers cannot be polled, the announcement sent to it should
	// contain the incarnation and the time at which it was
	// obtained previously.
	expectPoll(clientB, 0, 0, "", unavailable)
	expectPoll(clientA, 952, 997, "a2", nil)
	expectAnnounce(clientB, leaseValidationContext(961, 995, hash2, "b1", 995), 962, 998, "b1", nil)
	expectAnnounce(clientA, leaseValidationContext(961, 995, hash2, "a2", 997), 953, 999, "a2", nil)
	timer3, _, timerCreated3 := expectTimer()
	timerChannel2 <- time.Unix(1000, 0)
	<-timerCreated3
	testutil.RequireEqualProto(t, leaseValidationContext(962, 998, hash2, "b1", 998), get(sourceB))

	// If a storage server rejects a request, it may have observed
	// another incarnations hash in the meantime. Even though
	// polling yields the same incarnations hash, it should be
	// announced again.
	timer3.EXPECT().Stop().Return(true)
	expectPoll(clientB, 962, 1000, "b1", nil)
	expectPoll(clientA, 953, 1000, "a2", nil)
	expectAnnounce(clientB, leaseValidationContext(962, 1000, hash2, "b1", 1000), 963, 1001, "b1", nil)
	expectAnnounce(clientA, leaseValidationContext(962, 1000, hash2, "a2", 1000), 954, 1001, "a2", nil)
	_, timerChannel4, timerCreated4 := expectTimer()
	sourceB.ReportIncarnationMismatch(leaseValidationContext(962, 998, hash2, "b1", 998))
	testutil.RequireEqualProto(t, leaseValidationContext(963, 1001, hash2, "b1", 1001), get(sourceB))
	<-timerCreated4

	// Reports of mismatches for incarnations that have already
	// been refreshed should not cause the incarnations hash to be
	// announced again.
	testutil.RequireEqualProto(t, leaseValidationContext(963, 1001, hash2, "a2", 1001), get(sourceA))
	sourceA.ReportIncarnationMismatch(leaseValidationContext(962, 998, hash1, "a1", 996))
	expectPoll(clientB, 964, 1000, "b1", nil)
	expectPoll(clientA, 955, 1000, "a2", nil)
	timer5, _, timerCreated5 := expectTimer()
	timerChannel4 <- time.Unix(1000, 0)
	<-timerCreated5
	testutil.RequireEqualProto(t, leaseValidationContext(964, 1000, hash2, "a2", 1000), get(sourceA))

	timer5.EXPECT().Stop().Return(true)
	cancel()
	<-runDone
}
