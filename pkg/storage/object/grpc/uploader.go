package grpc

import (
	"context"
	"io"
	"runtime"
	"sync"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type uploader struct {
	client                       object_pb.UploaderClient
	leaseValidationContextSource object.LeaseValidationContextSource

	lock    sync.Mutex
	stream  *uploadObjectsStream
	opening *uploadObjectsStreamOpening
}

// uploadObjectsStreamOpening is the state of an UploadObjects() stream
// that is being created. Streams are created in the background, so
// that callers can stop waiting for it when their context is done, and
// so that the uploader's lock is not held while doing so.
type uploadObjectsStreamOpening struct {
	done chan struct{}
	err  error
}

// NewUploader creates an object uploader that forwards requests to
// store objects to a storage shard using gRPC. This is used by storage
// frontends.
//
// All operations are sent over a single UploadObjects() stream, which
// is created when needed. Operations are sent as soon as possible.
// Operations that are issued while previous ones are being sent are
// combined into a single message.
//
// Lease validation contexts obtained from leaseValidationContextSource
// are attached to all requests. These allow storage shards to validate
// leases of objects against the watermark of the cluster they are part
// of.
func NewUploader(client object_pb.UploaderClient, leaseValidationContextSource object.LeaseValidationContextSource) object.Uploader[object.GlobalReference, []byte] {
	return &uploader{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
	}
}

func (u *uploader) UploadObject(ctx context.Context, reference object.GlobalReference, contents *object.Contents, childrenLeases [][]byte, wantContentsIfIncomplete bool) (object.UploadObjectResult[[]byte], error) {
	operation := object_pb.UploadObjectsRequest_Operation_builder{
		Namespace: reference.GetNamespace().ToProto(),
		Reference: reference.GetRawReference(),
	}.Build()
	// TODO: Perform multiple operations if the combined size of all
	// leases exceeds gRPC's maximum message size.
	operation.SetOutgoingReferencesLeases(childrenLeases)
	operation.SetWantContentsIfIncomplete(wantContentsIfIncomplete)
	if contents != nil {
		if x := contents.GetFullData(); x != nil {
			operation.SetContents(x)
		} else {
			operation.SetContents(nil)
		}
	}

	result, err := object.CallWithLeaseValidationContext(
		ctx,
		u.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*object_pb.UploadObjectsResponse_Result, error) {
			return u.performOperation(ctx, reference, operation, leaseValidationContext)
		},
	)
	if err != nil {
		return nil, err
	}

	switch result.WhichType() {
	case object_pb.UploadObjectsResponse_Result_Complete_case:
		lease := result.GetComplete().GetLease()
		if len(lease) == 0 {
			return nil, status.Error(codes.Internal, "Server returned an empty lease for a complete object")
		}
		return object.UploadObjectComplete[[]byte]{
			Lease: lease,
		}, nil
	case object_pb.UploadObjectsResponse_Result_Incomplete_case:
		var incomplete object.UploadObjectIncomplete[[]byte]
		if contents := result.GetIncomplete().GetContents(); wantContentsIfIncomplete {
			incomplete.Contents, err = object.NewContentsFromFullData(reference.LocalReference, contents)
			if err != nil {
				return nil, util.StatusWrapWithCode(err, codes.Internal, "Server returned invalid object contents")
			}
		} else {
			if contents != nil {
				return nil, status.Error(codes.Internal, "Server returned object contents, even though the client did not requested them")
			}
		}

		wantLeases := result.GetIncomplete().GetWantOutgoingReferencesLeases()
		if len(wantLeases) == 0 {
			return nil, status.Error(codes.Internal, "Server returned an empty list of outgoing references for which leases are expired")
		}
		for i := 1; i < len(wantLeases); i++ {
			if wantLeases[i-1] >= wantLeases[i] {
				return nil, status.Error(codes.Internal, "Server returned list of outgoing references for which leases are expired that is not properly sorted")
			}
		}
		if degree := uint32(reference.GetDegree()); wantLeases[len(wantLeases)-1] >= degree {
			return nil, status.Error(codes.Internal, "List of outgoing references for which leases are expired contains indices that exceed the object's degree")
		}
		incomplete.WantOutgoingReferencesLeases = make([]int, 0, len(wantLeases))
		for _, lease := range wantLeases {
			incomplete.WantOutgoingReferencesLeases = append(incomplete.WantOutgoingReferencesLeases, int(lease))
		}
		return incomplete, nil
	case object_pb.UploadObjectsResponse_Result_Missing_case:
		if contents != nil {
			return nil, status.Error(codes.Internal, "Server reported the object as missing, even though contents were provided")
		}
		return object.UploadObjectMissing[[]byte]{}, nil
	default:
		return nil, status.Error(codes.Internal, "Server returned a result of an unknown type")
	}
}

// performOperation sends a single operation over the UploadObjects()
// stream, and waits for its result. Results containing an error are
// converted to an error, so that CallWithLeaseValidationContext() can
// retry operations rejected due to an incarnation mismatch.
func (u *uploader) performOperation(ctx context.Context, reference object.GlobalReference, operation *object_pb.UploadObjectsRequest_Operation, leaseValidationContext *object_pb.LeaseValidationContext) (*object_pb.UploadObjectsResponse_Result, error) {
	p := &pendingOperation{
		ctx:                    ctx,
		reference:              reference,
		leaseValidationContext: leaseValidationContext,
		done:                   make(chan struct{}),
	}

	u.lock.Lock()
	for u.stream == nil {
		opening := u.opening
		if opening == nil {
			opening = &uploadObjectsStreamOpening{done: make(chan struct{})}
			u.opening = opening
			go u.openStream(opening)
		}
		u.lock.Unlock()
		select {
		case <-opening.done:
		case <-ctx.Done():
			return nil, util.StatusFromContext(ctx)
		}
		if opening.err != nil {
			return nil, opening.err
		}
		// The stream may already have failed in the meantime,
		// in which case another one is created.
		u.lock.Lock()
	}
	s := u.stream

	// Results are matched with operations by identifier. The
	// operation message is only modified after the result of any
	// previous attempt has been received, meaning it is no longer
	// in use by the stream.
	id := s.nextID
	s.nextID++
	operation.SetId(id)
	p.operation = operation
	s.pending[id] = p
	s.queue = append(s.queue, p)
	if !s.sending {
		s.sending = true
		go s.sendQueued()
	}
	u.lock.Unlock()

	select {
	case <-p.done:
		if p.err != nil {
			return nil, p.err
		}
		if p.result.WhichType() == object_pb.UploadObjectsResponse_Result_Error_case {
			err := status.ErrorProto(p.result.GetError())
			if status.Code(err) == codes.OK {
				return nil, status.Error(codes.Internal, "Server returned an error result without an error code")
			}
			return nil, err
		}
		return p.result, nil
	case <-ctx.Done():
		// The operation may still be sent. This is harmless,
		// as operations are idempotent.
		return nil, util.StatusFromContext(ctx)
	}
}

// openStream creates a new UploadObjects() stream in the background.
// Upon success, the stream is used by subsequent operations.
func (u *uploader) openStream(opening *uploadObjectsStreamOpening) {
	// Use a context that is independent of the caller, as the
	// stream is shared by all operations.
	streamCtx, cancel := context.WithCancel(context.Background())
	client, err := u.client.UploadObjects(streamCtx)

	u.lock.Lock()
	u.opening = nil
	if err == nil {
		s := &uploadObjectsStream{
			uploader: u,
			client:   client,
			cancel:   cancel,
			pending:  map[uint64]*pendingOperation{},
		}
		u.stream = s
		go s.receiveResults()
	} else {
		cancel()
		opening.err = err
	}
	u.lock.Unlock()
	close(opening.done)
}

// pendingOperation is an operation that has been queued for
// transmission over an UploadObjects() stream, and for which no result
// has been received yet.
type pendingOperation struct {
	ctx                    context.Context
	reference              object.GlobalReference
	operation              *object_pb.UploadObjectsRequest_Operation
	leaseValidationContext *object_pb.LeaseValidationContext

	done   chan struct{}
	result *object_pb.UploadObjectsResponse_Result
	err    error
}

// uploadObjectsStream is the state of an UploadObjects() stream that
// is used by an uploader. Fields other than client and cancel are
// protected by the uploader's lock.
type uploadObjectsStream struct {
	uploader *uploader
	client   grpc.BidiStreamingClient[object_pb.UploadObjectsRequest, object_pb.UploadObjectsResponse]
	cancel   context.CancelFunc

	nextID  uint64
	pending map[uint64]*pendingOperation
	queue   []*pendingOperation
	sending bool
	failed  bool
}

// sendQueued sends messages containing queued operations, until the
// queue is empty.
func (s *uploadObjectsStream) sendQueued() {
	u := s.uploader
	for {
		// Let goroutines that are about to queue operations do
		// so first, so that they are sent in the same message.
		runtime.Gosched()

		u.lock.Lock()
		if s.failed {
			u.lock.Unlock()
			return
		}

		// Combine queued operations that use the same lease
		// validation context into a single message. Objects of
		// the maximum size are guaranteed to fit in a message,
		// so keep messages below that size, unless they consist
		// of a single operation.
		var leaseValidationContext *object_pb.LeaseValidationContext
		var operations []*object_pb.UploadObjectsRequest_Operation
		sizeBytes := 0
		for len(s.queue) > 0 {
			p := s.queue[0]
			if p.ctx.Err() != nil {
				// Caller is no longer waiting.
				s.queue = s.queue[1:]
				delete(s.pending, p.operation.GetId())
				continue
			}
			operationSizeBytes := proto.Size(p.operation)
			if len(operations) > 0 && (p.leaseValidationContext != leaseValidationContext ||
				sizeBytes+operationSizeBytes > p.reference.GetReferenceFormat().GetMaximumObjectSizeBytes()) {
				break
			}
			s.queue = s.queue[1:]
			leaseValidationContext = p.leaseValidationContext
			operations = append(operations, p.operation)
			sizeBytes += operationSizeBytes
		}
		if len(s.queue) == 0 {
			// Release the memory of the backing array.
			s.queue = nil
		}
		if len(operations) == 0 {
			s.sending = false
			u.lock.Unlock()
			return
		}
		u.lock.Unlock()

		if err := s.client.Send(object_pb.UploadObjectsRequest_builder{
			LeaseValidationContext: leaseValidationContext,
			Operations:             operations,
		}.Build()); err != nil {
			// The reason of the failure is returned by
			// Recv(), which causes all pending operations
			// to fail. Make sure no new operations are
			// queued in the meantime.
			u.lock.Lock()
			s.detachLocked()
			u.lock.Unlock()
			return
		}
	}
}

// receiveResults receives results of operations from the stream, until
// the stream fails.
func (s *uploadObjectsStream) receiveResults() {
	u := s.uploader
	for {
		response, err := s.client.Recv()
		if err != nil {
			if err == io.EOF {
				err = status.Error(codes.Unavailable, "Server closed the stream")
			}
			s.fail(err)
			return
		}

		u.lock.Lock()
		for _, result := range response.GetResults() {
			p, ok := s.pending[result.GetId()]
			if !ok {
				u.lock.Unlock()
				s.fail(status.Errorf(codes.Internal, "Server returned a result for operation %d, which is not pending", result.GetId()))
				return
			}
			delete(s.pending, result.GetId())
			p.result = result
			close(p.done)
		}
		u.lock.Unlock()
	}
}

// detachLocked ensures that no further operations are queued on the
// stream. Subsequent operations cause a new stream to be created.
func (s *uploadObjectsStream) detachLocked() {
	s.failed = true
	if s.uploader.stream == s {
		s.uploader.stream = nil
	}
}

// fail causes all pending operations to fail, and closes the stream.
func (s *uploadObjectsStream) fail(err error) {
	err = util.StatusWrap(err, "Stream of operations failed")
	u := s.uploader
	u.lock.Lock()
	s.detachLocked()
	for _, p := range s.pending {
		p.err = err
		close(p.done)
	}
	s.pending = nil
	s.queue = nil
	u.lock.Unlock()
	s.cancel()
}
