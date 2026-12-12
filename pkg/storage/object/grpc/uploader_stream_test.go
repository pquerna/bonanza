package grpc_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_grpc "bonanza.build/pkg/storage/object/grpc"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.uber.org/mock/gomock"
)

// channelUploadObjectsClient is an UploadObjects() stream whose
// messages are exchanged through channels, so that tests can control
// when operations are sent and results are returned.
type channelUploadObjectsClient struct {
	grpc.ClientStream

	requests  chan *object_pb.UploadObjectsRequest
	responses chan *object_pb.UploadObjectsResponse
	err       error
}

func newChannelUploadObjectsClient() *channelUploadObjectsClient {
	return &channelUploadObjectsClient{
		requests:  make(chan *object_pb.UploadObjectsRequest),
		responses: make(chan *object_pb.UploadObjectsResponse),
	}
}

func (s *channelUploadObjectsClient) Send(request *object_pb.UploadObjectsRequest) error {
	s.requests <- request
	return nil
}

func (s *channelUploadObjectsClient) Recv() (*object_pb.UploadObjectsResponse, error) {
	response, ok := <-s.responses
	if !ok {
		return nil, s.err
	}
	return response, nil
}

// respond returns a result of type 'complete' for an operation.
func (s *channelUploadObjectsClient) respond(operation *object_pb.UploadObjectsRequest_Operation, lease byte) {
	s.responses <- object_pb.UploadObjectsResponse_builder{
		Results: []*object_pb.UploadObjectsResponse_Result{
			object_pb.UploadObjectsResponse_Result_builder{
				Id: operation.GetId(),
				Complete: object_pb.UploadObjectsResponse_Result_Complete_builder{
					Lease: []byte{lease},
				}.Build(),
			}.Build(),
		},
	}.Build()
}

func newTestReference(i int) object.GlobalReference {
	return object.MustNewSHA256V1GlobalReference("hello/world", fmt.Sprintf("%064x", i+1), 100, 0, 0, 0)
}

type uploadObjectOutcome struct {
	result object.UploadObjectResult[[]byte]
	err    error
}

// startUploadObject performs an existence check in the background.
func startUploadObject(ctx context.Context, uploader object.Uploader[object.GlobalReference, []byte], reference object.GlobalReference) <-chan uploadObjectOutcome {
	outcome := make(chan uploadObjectOutcome, 1)
	go func() {
		result, err := uploader.UploadObject(ctx, reference, nil, nil, false)
		outcome <- uploadObjectOutcome{result: result, err: err}
	}()
	return outcome
}

// waitForOperationCounts waits until the uploader has the provided
// number of queued and pending operations.
func waitForOperationCounts(t *testing.T, uploader object.Uploader[object.GlobalReference, []byte], queued, pending int) {
	require.Eventually(t, func() bool {
		q, p := object_grpc.GetUploaderOperationCounts(uploader)
		return q == queued && p == pending
	}, time.Minute, time.Millisecond)
}

func TestUploaderStream(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)

	t.Run("OutOfOrderResults", func(t *testing.T) {
		// Results may be returned in any order. A slow
		// operation should not delay the results of others.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		request1 := <-stream.requests
		require.Len(t, request1.GetOperations(), 1)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		request2 := <-stream.requests
		require.Len(t, request2.GetOperations(), 1)
		require.NotEqual(t, request1.GetOperations()[0].GetId(), request2.GetOperations()[0].GetId())

		stream.respond(request2.GetOperations()[0], 2)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{2}}}, <-outcome2)
		stream.respond(request1.GetOperations()[0], 1)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{1}}}, <-outcome1)
	})

	t.Run("Coalescing", func(t *testing.T) {
		// Operations that are issued while a message is being
		// sent should be combined into a single message.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		waitForOperationCounts(t, uploader, 0, 1)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		outcome3 := startUploadObject(ctx, uploader, newTestReference(3))
		waitForOperationCounts(t, uploader, 2, 3)

		request1 := <-stream.requests
		require.Len(t, request1.GetOperations(), 1)
		request2 := <-stream.requests
		require.Len(t, request2.GetOperations(), 2)

		stream.respond(request1.GetOperations()[0], 1)
		stream.respond(request2.GetOperations()[0], 2)
		stream.respond(request2.GetOperations()[1], 3)
		for _, outcome := range []<-chan uploadObjectOutcome{outcome1, outcome2, outcome3} {
			o := <-outcome
			require.NoError(t, o.err)
			require.IsType(t, object.UploadObjectComplete[[]byte]{}, o.result)
		}
	})

	t.Run("CanceledWhileQueued", func(t *testing.T) {
		// Operations whose callers are no longer waiting by the
		// time they are sent should be discarded.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		waitForOperationCounts(t, uploader, 0, 1)
		ctx2, cancel2 := context.WithCancel(ctx)
		outcome2 := startUploadObject(ctx2, uploader, newTestReference(2))
		waitForOperationCounts(t, uploader, 1, 2)
		cancel2()
		o := <-outcome2
		testutil.RequireEqualStatus(t, status.Error(codes.Canceled, "context canceled"), o.err)

		request1 := <-stream.requests
		require.Len(t, request1.GetOperations(), 1)
		stream.respond(request1.GetOperations()[0], 1)
		require.NoError(t, (<-outcome1).err)

		outcome3 := startUploadObject(ctx, uploader, newTestReference(3))
		request3 := <-stream.requests
		require.Equal(t, newTestReference(3).GetRawReference(), request3.GetOperations()[0].GetReference())
		require.Len(t, request3.GetOperations(), 1)
		stream.respond(request3.GetOperations()[0], 3)
		require.NoError(t, (<-outcome3).err)
	})

	t.Run("StreamFailure", func(t *testing.T) {
		// If the stream fails, all pending operations should
		// fail. Subsequent operations should use a new stream.
		client := NewMockUploaderClient(ctrl)
		stream1 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream1, nil)
		uploader := object_grpc.NewUploader(client, nil)

		outcome1 := startUploadObject(ctx, uploader, newTestReference(1))
		<-stream1.requests
		stream1.err = status.Error(codes.Unavailable, "Server offline")
		close(stream1.responses)
		testutil.RequireEqualStatus(t, status.Error(codes.Unavailable, "Stream of operations failed: Server offline"), (<-outcome1).err)

		stream2 := newChannelUploadObjectsClient()
		client.EXPECT().UploadObjects(gomock.Any()).Return(stream2, nil)
		outcome2 := startUploadObject(ctx, uploader, newTestReference(2))
		request2 := <-stream2.requests
		stream2.respond(request2.GetOperations()[0], 2)
		require.NoError(t, (<-outcome2).err)
	})

	t.Run("SlowStreamCreation", func(t *testing.T) {
		// Creating the stream blocks, e.g. because the
		// connection to the server is still being established.
		// Callers must still respect their own deadlines, as
		// opposed to waiting for the stream indefinitely, or
		// for the lock held by the caller creating it.
		client := NewMockUploaderClient(ctrl)
		stream := newChannelUploadObjectsClient()
		allowStreamCreation := make(chan struct{})
		var allowOnce sync.Once
		allow := func() { allowOnce.Do(func() { close(allowStreamCreation) }) }
		defer allow()
		client.EXPECT().UploadObjects(gomock.Any()).DoAndReturn(
			func(ctx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse], error) {
				<-allowStreamCreation
				return stream, nil
			},
		).Times(1)
		uploader := object_grpc.NewUploader(client, nil)

		const callersCount = 3
		outcomes := make([]<-chan uploadObjectOutcome, 0, callersCount)
		for i := range callersCount {
			operationCtx, cancelOperation := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancelOperation()
			outcomes = append(outcomes, startUploadObject(operationCtx, uploader, newTestReference(i)))
		}
		for _, outcome := range outcomes {
			select {
			case o := <-outcome:
				require.Equal(t, codes.DeadlineExceeded, status.Code(o.err))
			case <-time.After(10 * time.Second):
				t.Fatal("Caller did not respect its deadline while the stream was being created")
			}
		}

		// Once the stream has been created, it is used by
		// subsequent operations.
		allow()
		outcome := startUploadObject(ctx, uploader, newTestReference(callersCount))
		request := <-stream.requests
		require.Len(t, request.GetOperations(), 1)
		stream.respond(request.GetOperations()[0], 1)
		require.Equal(t, uploadObjectOutcome{result: object.UploadObjectComplete[[]byte]{Lease: []byte{1}}}, <-outcome)
	})
}
