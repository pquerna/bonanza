package grpc_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	tag_grpc "bonanza.build/pkg/storage/tag/grpc"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.uber.org/mock/gomock"
)

// The types below connect the client side of a bidirectional stream
// to the server side through channels, so that the streaming tag
// resolver and updater can be tested against the actual servers.
type pipeClientStream[TRequest, TResponse any] struct {
	grpc.ClientStream
	ctx       context.Context
	requests  chan *TRequest
	responses chan *TResponse
}

func (s *pipeClientStream[TRequest, TResponse]) Send(request *TRequest) error {
	select {
	case s.requests <- request:
		return nil
	case <-s.ctx.Done():
		return io.EOF
	}
}

func (s *pipeClientStream[TRequest, TResponse]) Recv() (*TResponse, error) {
	select {
	case response := <-s.responses:
		return response, nil
	case <-s.ctx.Done():
		return nil, status.Error(codes.Canceled, "Stream canceled")
	}
}

type pipeServerStream[TRequest, TResponse any] struct {
	grpc.ServerStream
	ctx       context.Context
	requests  chan *TRequest
	responses chan *TResponse
}

func (s *pipeServerStream[TRequest, TResponse]) Context() context.Context {
	return s.ctx
}

func (s *pipeServerStream[TRequest, TResponse]) Recv() (*TRequest, error) {
	select {
	case request := <-s.requests:
		return request, nil
	case <-s.ctx.Done():
		return nil, status.Error(codes.Canceled, "Stream canceled")
	}
}

func (s *pipeServerStream[TRequest, TResponse]) Send(response *TResponse) error {
	select {
	case s.responses <- response:
		return nil
	case <-s.ctx.Done():
		return status.Error(codes.Canceled, "Stream canceled")
	}
}

func newPipe[TRequest, TResponse any](ctx context.Context) (*pipeClientStream[TRequest, TResponse], *pipeServerStream[TRequest, TResponse]) {
	requests := make(chan *TRequest)
	responses := make(chan *TResponse)
	return &pipeClientStream[TRequest, TResponse]{ctx: ctx, requests: requests, responses: responses},
		&pipeServerStream[TRequest, TResponse]{ctx: ctx, requests: requests, responses: responses}
}

// blockingResolver is a tag resolver whose calls block until they are
// released by the test.
type blockingResolver struct {
	lock    sync.Mutex
	values  map[tag.Key]tag.SignedValue
	release map[tag.Key]chan struct{}
}

func (r *blockingResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	r.lock.Lock()
	release := r.release[key]
	value, ok := r.values[key]
	r.lock.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return tag.SignedValue{}, false, status.Error(codes.Canceled, "Canceled")
		}
	}
	if !ok {
		return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
	}
	return value, true, nil
}

func TestStreamingResolver(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	newKey := func(i int) tag.Key {
		return tag.Key{
			SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
			Hash:               [...]byte{byte(i), byte(i >> 8), 31: 0},
		}
	}
	base := &blockingResolver{
		values:  map[tag.Key]tag.SignedValue{},
		release: map[tag.Key]chan struct{}{},
	}
	const keysCount = 500
	for i := 0; i < keysCount; i++ {
		key := newKey(i)
		value := tag.Value{
			Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(100+i), 0, 0, 0),
			Timestamp: time.Unix(1000, 0),
		}
		base.values[key], err = value.Sign(privateKey, key.Hash)
		require.NoError(t, err)
	}
	slowKey := newKey(0)
	releaseSlowKey := make(chan struct{})
	base.release[slowKey] = releaseSlowKey
	missingKey := newKey(keysCount)

	// Let the client talk to an actual server through a pipe. Only
	// a single stream should be created.
	server := tag.NewResolverServer(base, nil, nil)
	client := NewMockResolverClient(ctrl)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	).Times(1)
	resolver := tag_grpc.NewStreamingResolver(client, nil /* verifySignatures = */, true)

	// Issue an operation that blocks on the server.
	slowDone := make(chan error, 1)
	go func() {
		_, _, err := resolver.ResolveTag(ctx, namespace, slowKey, nil)
		slowDone <- err
	}()

	// Operations that are issued afterwards must complete, even
	// though the first one is still in progress. Failures of
	// individual operations must not affect the stream.
	// Assertions are made on the test's goroutine, as
	// require.*() may only be called from there.
	type resolveResult struct {
		signedValue tag.SignedValue
		complete    bool
		err         error
	}
	var wg sync.WaitGroup
	results := make([]resolveResult, keysCount)
	for i := 1; i < keysCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			signedValue, complete, err := resolver.ResolveTag(ctx, namespace, newKey(i), nil)
			results[i] = resolveResult{signedValue: signedValue, complete: complete, err: err}
		}()
	}
	wg.Wait()
	for i := 1; i < keysCount; i++ {
		require.NoError(t, results[i].err, "Key %d", i)
		require.True(t, results[i].complete, "Key %d", i)
		expectedValue := base.values[newKey(i)]
		require.True(t, expectedValue.Equal(results[i].signedValue), "Key %d", i)
	}
	_, _, err = resolver.ResolveTag(ctx, namespace, missingKey, nil)
	require.Equal(t, codes.NotFound, status.Code(err))
	select {
	case <-slowDone:
		t.Fatal("Slow operation completed before it was released")
	default:
	}

	close(releaseSlowKey)
	require.NoError(t, <-slowDone)
}

func newTestKeyAndValue(t *testing.T, i int) (tag.Key, tag.SignedValue) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
		Hash:               [...]byte{byte(i), byte(i >> 8), 31: 0},
	}
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", uint32(100+i), 0, 0, 0),
		Timestamp: time.Unix(1000, 0),
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	return key, signedValue
}

func TestStreamingResolverStreamFailure(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	key, signedValue := newTestKeyAndValue(t, 1)
	release := make(chan struct{})
	base := &blockingResolver{
		values:  map[tag.Key]tag.SignedValue{key: signedValue},
		release: map[tag.Key]chan struct{}{key: release},
	}
	server := tag.NewResolverServer(base, nil, nil)
	client := NewMockResolverClient(ctrl)
	resolver := tag_grpc.NewStreamingResolver(client, nil /* verifySignatures = */, true)

	// The first stream breaks while an operation is in progress.
	// The operation must fail, as opposed to hanging.
	firstStreamCtx, breakFirstStream := context.WithCancel(ctx)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](firstStreamCtx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	)
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := resolver.ResolveTag(ctx, namespace, key, nil)
		firstDone <- err
	}()
	select {
	case err := <-firstDone:
		t.Fatalf("Operation completed before the stream broke: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	breakFirstStream()
	err := <-firstDone
	require.Equal(t, codes.Canceled, status.Code(err))
	require.ErrorContains(t, err, "Stream of operations failed")

	// Subsequent operations must cause a new stream to be created.
	close(release)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	)
	resolvedValue, complete, err := resolver.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.True(t, signedValue.Equal(resolvedValue))
}

// recordingUpdater is a tag updater that records the tags that are
// stored, and fails for tags for which an error is registered.
type recordingUpdater struct {
	lock    sync.Mutex
	updated map[tag.Key][]byte
	errors  map[tag.Key]error
}

func (u *recordingUpdater) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) error {
	u.lock.Lock()
	defer u.lock.Unlock()
	if err := u.errors[key]; err != nil {
		return err
	}
	u.updated[key] = lease
	return nil
}

// switchingLeaseValidationContextSource initially returns a lease
// validation context for the wrong incarnation of a storage server,
// and switches to the right one after a mismatch is reported.
type switchingLeaseValidationContextSource struct {
	lock       sync.Mutex
	mismatches int
}

func (s *switchingLeaseValidationContextSource) GetLeaseValidationContext(ctx context.Context) (*object_pb.LeaseValidationContext, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	incarnation := []byte("old-incarnation")
	if s.mismatches > 0 {
		incarnation = []byte("incarnation")
	}
	return object_pb.LeaseValidationContext_builder{
		Watermark: object_pb.Watermark_builder{
			ObtainedAt: timestamppb.Now(),
		}.Build(),
		IncarnationsHash:    []byte("hash"),
		ExpectedIncarnation: incarnation,
	}.Build(), nil
}

func (s *switchingLeaseValidationContextSource) ReportIncarnationMismatch(leaseValidationContext *object_pb.LeaseValidationContext) {
	s.lock.Lock()
	s.mismatches++
	s.lock.Unlock()
}

func TestStreamingUpdater(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	goodKey, goodValue := newTestKeyAndValue(t, 1)
	badKey, badValue := newTestKeyAndValue(t, 2)
	base := &recordingUpdater{
		updated: map[tag.Key][]byte{},
		errors:  map[tag.Key]error{badKey: status.Error(codes.ResourceExhausted, "Disk full")},
	}
	server := tag.NewUpdaterServer(
		base,
		object.NewWatermark(clock.SystemClock, time.Minute, []byte("incarnation"), []byte("hash"), func() {}),
		/* verifySignatures = */ true,
	)
	client := NewMockUpdaterClient(ctrl)
	client.EXPECT().UpdateTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.UpdateTagsRequest, tag_pb.UpdateTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.UpdateTagsRequest, tag_pb.UpdateTagsResponse](ctx)
			go server.UpdateTags(serverStream)
			return clientStream, nil
		},
	).Times(1)
	source := &switchingLeaseValidationContextSource{}
	updater := tag_grpc.NewStreamingUpdater(client, source)

	// The first attempt is rejected per operation, because the lease
	// validation context is for the wrong incarnation. This must not
	// terminate the stream, so that the retry can use it.
	require.NoError(t, updater.UpdateTag(ctx, namespace, goodKey, goodValue, []byte("lease")))
	require.Equal(t, 1, source.mismatches)
	require.Equal(t, map[tag.Key][]byte{goodKey: []byte("lease")}, base.updated)

	// Failures of individual operations are returned to the caller,
	// and don't affect the stream either.
	err := updater.UpdateTag(ctx, namespace, badKey, badValue, []byte("lease"))
	testutil.RequireEqualStatus(t, status.Error(codes.ResourceExhausted, "Disk full"), err)
	require.NoError(t, updater.UpdateTag(ctx, namespace, goodKey, goodValue, []byte("lease2")))
	require.Equal(t, map[tag.Key][]byte{goodKey: []byte("lease2")}, base.updated)
}

// deadlineObservingResolver is a tag resolver whose calls block until
// their context is done, reporting why.
type deadlineObservingResolver struct {
	contextErrors chan error
}

func (r *deadlineObservingResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	<-ctx.Done()
	r.contextErrors <- ctx.Err()
	return tag.SignedValue{}, false, util.StatusFromContext(ctx)
}

func TestStreamingResolverDeadline(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The stream outlives individual operations, so the deadline of
	// the caller must be propagated as part of the operation. If it
	// isn't, the server keeps processing operations that nobody is
	// waiting for, each occupying a worker.
	base := &deadlineObservingResolver{contextErrors: make(chan error, 1)}
	server := tag.NewResolverServer(base, nil, nil)
	client := NewMockResolverClient(ctrl)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	)
	resolver := tag_grpc.NewStreamingResolver(client, nil /* verifySignatures = */, true)

	key, _ := newTestKeyAndValue(t, 1)
	operationCtx, cancelOperation := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelOperation()
	_, _, err := resolver.ResolveTag(operationCtx, object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}, key, nil)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))

	select {
	case err := <-base.contextErrors:
		require.Equal(t, context.DeadlineExceeded, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Deadline of the operation was not propagated to the server")
	}
}

func TestStreamingResolverSlowStreamCreation(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	key, signedValue := newTestKeyAndValue(t, 1)
	server := tag.NewResolverServer(&blockingResolver{
		values:  map[tag.Key]tag.SignedValue{key: signedValue},
		release: map[tag.Key]chan struct{}{},
	}, nil, nil)

	// Creating the stream blocks, e.g. because the connection to the
	// server is still being established. Callers must still respect
	// their own deadlines, as opposed to waiting for the stream
	// indefinitely.
	allowStreamCreation := make(chan struct{})
	client := NewMockResolverClient(ctrl)
	client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
		func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
			<-allowStreamCreation
			clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
			go server.ResolveTags(serverStream)
			return clientStream, nil
		},
	).Times(1)
	resolver := tag_grpc.NewStreamingResolver(client, nil /* verifySignatures = */, true)

	const callersCount = 3
	errs := make(chan error, callersCount)
	for range callersCount {
		go func() {
			operationCtx, cancelOperation := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancelOperation()
			_, _, err := resolver.ResolveTag(operationCtx, namespace, key, nil)
			errs <- err
		}()
	}
	for range callersCount {
		select {
		case err := <-errs:
			require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		case <-time.After(10 * time.Second):
			t.Fatal("Caller did not respect its deadline while the stream was being created")
		}
	}

	// Once the stream has been created, it is used by subsequent
	// operations.
	close(allowStreamCreation)
	resolvedValue, complete, err := resolver.ResolveTag(ctx, namespace, key, nil)
	require.NoError(t, err)
	require.True(t, complete)
	require.True(t, signedValue.Equal(resolvedValue))
}

func TestStreamingResolverVerification(t *testing.T) {
	// Storage frontends use the streaming resolver to talk to
	// storage shards. Depending on BONANZA_PROTO_C3, they may be
	// configured not to verify the signatures of values returned
	// by storage shards. Values must then be returned as is.
	namespace := object.Namespace{ReferenceFormat: object.SHA256V1ReferenceFormat}
	validKey, validValue := newTestKeyAndValue(t, 1)
	forgedKey, forgedValue := newTestKeyAndValue(t, 2)
	forgedValue.Signature[0] ^= 1
	base := &blockingResolver{
		values: map[tag.Key]tag.SignedValue{
			validKey:  validValue,
			forgedKey: forgedValue,
		},
	}
	server := tag.NewResolverServer(base, nil, nil)

	for _, verifySignatures := range []bool{true, false} {
		t.Run(fmt.Sprintf("VerifySignatures=%t", verifySignatures), func(t *testing.T) {
			ctrl, ctx := gomock.WithContext(context.Background(), t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			client := NewMockResolverClient(ctrl)
			client.EXPECT().ResolveTags(gomock.Any()).DoAndReturn(
				func(streamCtx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse], error) {
					clientStream, serverStream := newPipe[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse](ctx)
					go server.ResolveTags(serverStream)
					return clientStream, nil
				},
			).Times(1)
			resolver := tag_grpc.NewStreamingResolver(client, nil, verifySignatures)

			resolvedValue, complete, err := resolver.ResolveTag(ctx, namespace, validKey, nil)
			require.NoError(t, err)
			require.True(t, complete)
			require.True(t, validValue.Equal(resolvedValue))

			resolvedValue, complete, err = resolver.ResolveTag(ctx, namespace, forgedKey, nil)
			if verifySignatures {
				require.Equal(t, codes.Internal, status.Code(err), "%v", err)
			} else {
				require.NoError(t, err)
				require.True(t, complete)
				require.True(t, forgedValue.Equal(resolvedValue))
			}
		})
	}
}
