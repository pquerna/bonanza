package object

import (
	"context"
	"io"
	"runtime"
	"sync"
	"time"

	"bonanza.build/pkg/proto/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type uploaderServer struct {
	uploader                          Uploader[GlobalReference, []byte]
	clusterWatermark                  *Watermark
	getWatermark                      func() (time.Time, time.Time)
	maximumConcurrentUploadsPerStream int
}

// NewUploaderServer creates a gRPC server object for exposing an
// Uploader. This is used by storage shards to make objects contained
// in their object store accessible to storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark. getWatermark is used to report the
// watermark of the storage shard to storage frontends, together with
// the current time. At most maximumConcurrentUploadsPerStream
// operations of each UploadObjects() stream are either in progress, or
// completed while their results have not been sent yet.
func NewUploaderServer(uploader Uploader[GlobalReference, []byte], clusterWatermark *Watermark, getWatermark func() (watermark, now time.Time), maximumConcurrentUploadsPerStream int) object.UploaderServer {
	return &uploaderServer{
		uploader:                          uploader,
		clusterWatermark:                  clusterWatermark,
		getWatermark:                      getWatermark,
		maximumConcurrentUploadsPerStream: maximumConcurrentUploadsPerStream,
	}
}

func (s *uploaderServer) UploadObjects(stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse]) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	results := uploadObjectsResults{
		wakeup: make(chan struct{}, 1),
		slots:  make(chan struct{}, s.maximumConcurrentUploadsPerStream),
	}
	sendErr := make(chan error, 1)
	go func() {
		err := results.sendAll(ctx, stream)
		if err != nil {
			cancel()
		}
		sendErr <- err
	}()

	var workersWait sync.WaitGroup
	receiveErr := s.receiveOperations(ctx, stream, &results, &workersWait)
	if receiveErr != nil {
		cancel()
	}
	workersWait.Wait()
	results.close()
	if err := <-sendErr; receiveErr == nil {
		return err
	}
	return receiveErr
}

// receiveOperations receives operations from an UploadObjects() stream
// and hands them to a pool of workers, until the client closes its side
// of the stream. Workers are started on demand and are kept until the
// stream ends, so that operations don't each pay for creating a
// goroutine and growing its stack.
//
// Every operation holds a slot from the moment it is received until
// its result has been sent. If all slots are taken, no further messages
// are read from the stream, causing gRPC's flow control to make the
// client wait. Counting results that have not been sent ensures that a
// client that does not read results can't make the server buffer them
// without bound.
func (s *uploaderServer) receiveOperations(ctx context.Context, stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse], results *uploadObjectsResults, workersWait *sync.WaitGroup) error {
	operations := make(chan *object.UploadObjectsRequest_Operation)
	defer close(operations)
	workersCount := 0
	for {
		request, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		if err := s.clusterWatermark.ProcessLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
			errorStatus := status.Convert(util.StatusWrap(err, "Invalid lease validation context")).Proto()
			for _, operation := range request.GetOperations() {
				if err := results.acquireSlot(ctx); err != nil {
					return err
				}
				results.add(object.UploadObjectsResponse_Result_builder{
					Id:    operation.GetId(),
					Error: errorStatus,
				}.Build())
			}
			continue
		}

		for _, operation := range request.GetOperations() {
			if err := results.acquireSlot(ctx); err != nil {
				return err
			}

			// Hand the operation to an idle worker, or start a
			// new one if the limit has not been reached yet.
			select {
			case operations <- operation:
				continue
			default:
			}
			if workersCount < s.maximumConcurrentUploadsPerStream {
				workersCount++
				workersWait.Add(1)
				go func() {
					results.add(s.uploadObject(ctx, operation))
					for operation := range operations {
						results.add(s.uploadObject(ctx, operation))
					}
					workersWait.Done()
				}()
				continue
			}
			select {
			case operations <- operation:
			case <-ctx.Done():
				return util.StatusFromContext(ctx)
			}
		}
	}
}

// uploadObject performs a single operation received through
// UploadObjects(), after the lease validation context has been
// processed.
func (s *uploaderServer) uploadObject(ctx context.Context, operation *object.UploadObjectsRequest_Operation) *object.UploadObjectsResponse_Result {
	result, err := s.getUploadObjectResult(ctx, operation)
	if err != nil {
		result = &object.UploadObjectsResponse_Result{}
		result.SetError(status.Convert(err).Proto())
	}
	result.SetId(operation.GetId())
	return result
}

func (s *uploaderServer) getUploadObjectResult(ctx context.Context, operation *object.UploadObjectsRequest_Operation) (*object.UploadObjectsResponse_Result, error) {
	namespace, err := NewNamespace(operation.GetNamespace())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid namespace")
	}
	reference, err := namespace.NewGlobalReference(operation.GetReference())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid reference")
	}
	var contents *Contents
	if data := operation.GetContents(); len(data) > 0 {
		contents, err = NewContentsFromFullData(reference.LocalReference, data)
		if err != nil {
			return nil, util.StatusWrap(err, "Invalid object contents")
		}
	}

	degree := reference.GetDegree()
	if l := len(operation.GetOutgoingReferencesLeases()); l != 0 && l != degree {
		return nil, status.Errorf(codes.InvalidArgument, "Client provided %d leases, even though the object has a degree of %d", l, degree)
	}

	if operation.GetWantContentsIfIncomplete() {
		if contents != nil {
			return nil, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though it is already in possession of them")
		}
		if degree == 0 {
			return nil, status.Error(codes.InvalidArgument, "Client requested the object's contents, even though the object does not have any outgoing references")
		}
	}

	result, err := s.uploader.UploadObject(
		ctx,
		reference,
		contents,
		operation.GetOutgoingReferencesLeases(),
		operation.GetWantContentsIfIncomplete(),
	)
	if err != nil {
		return nil, err
	}

	response := &object.UploadObjectsResponse_Result{}
	switch resultData := result.(type) {
	case UploadObjectComplete[[]byte]:
		response.SetComplete(object.UploadObjectsResponse_Result_Complete_builder{
			Lease: resultData.Lease,
		}.Build())
	case UploadObjectIncomplete[[]byte]:
		var contents []byte
		if resultData.Contents != nil {
			contents = resultData.Contents.GetFullData()
		}
		wantLeases := make([]uint32, 0, len(resultData.WantOutgoingReferencesLeases))
		for _, lease := range resultData.WantOutgoingReferencesLeases {
			wantLeases = append(wantLeases, uint32(lease))
		}
		response.SetIncomplete(object.UploadObjectsResponse_Result_Incomplete_builder{
			Contents:                     contents,
			WantOutgoingReferencesLeases: wantLeases,
		}.Build())
	case UploadObjectMissing[[]byte]:
		response.SetMissing(&emptypb.Empty{})
	default:
		panic("unexpected upload object result")
	}
	return response, nil
}

// uploadObjectsResults holds the results of operations received
// through UploadObjects() that have completed, but have not been sent
// to the client yet.
type uploadObjectsResults struct {
	lock    sync.Mutex
	results []*object.UploadObjectsResponse_Result
	closed  bool
	wakeup  chan struct{}

	// Every operation holds a slot from the moment it is received,
	// until its result has been sent.
	slots chan struct{}
}

// acquireSlot waits until fewer than maximumConcurrentUploadsPerStream
// operations are in progress or awaiting the transmission of their
// results.
func (r *uploadObjectsResults) acquireSlot(ctx context.Context) error {
	select {
	case r.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return util.StatusFromContext(ctx)
	}
}

func (r *uploadObjectsResults) add(result *object.UploadObjectsResponse_Result) {
	r.lock.Lock()
	r.results = append(r.results, result)
	r.lock.Unlock()
	r.wake()
}

// close indicates that no further results will be added.
func (r *uploadObjectsResults) close() {
	r.lock.Lock()
	r.closed = true
	r.lock.Unlock()
	r.wake()
}

func (r *uploadObjectsResults) wake() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// sendAll sends results to the client as they are added, until
// close() is called. Results that are added while previous ones are
// being sent are combined into a single message.
func (r *uploadObjectsResults) sendAll(ctx context.Context, stream grpc.BidiStreamingServer[object.UploadObjectsRequest, object.UploadObjectsResponse]) error {
	for {
		select {
		case <-r.wakeup:
		case <-ctx.Done():
			return util.StatusFromContext(ctx)
		}

		// Let workers that are about to complete operations add
		// their results first, so that they are sent in the same
		// message.
		runtime.Gosched()

		r.lock.Lock()
		results, closed := r.results, r.closed
		r.results = nil
		r.lock.Unlock()

		for len(results) > 0 {
			// Objects of the maximum size are guaranteed to fit
			// in a message, so keep messages below that size,
			// unless they consist of a single result.
			count, sizeBytes := 1, proto.Size(results[0])
			for count < len(results) {
				resultSizeBytes := proto.Size(results[count])
				if sizeBytes+resultSizeBytes > maximumObjectSizeBytes {
					break
				}
				sizeBytes += resultSizeBytes
				count++
			}
			if err := stream.Send(object.UploadObjectsResponse_builder{
				Results: results[:count],
			}.Build()); err != nil {
				return err
			}
			for range count {
				<-r.slots
			}
			results = results[count:]
		}
		if closed {
			return nil
		}
	}
}

func (s *uploaderServer) GetWatermark(ctx context.Context, request *object.GetWatermarkRequest) (*object.GetWatermarkResponse, error) {
	// Storage frontends may provide a lease validation context to
	// announce a new incarnations hash. Process it before obtaining
	// the watermark, so that the watermark that is returned
	// accounts for leases having been invalidated.
	if leaseValidationContext := request.GetLeaseValidationContext(); leaseValidationContext != nil {
		if err := s.clusterWatermark.ProcessLeaseValidationContext(leaseValidationContext); err != nil {
			return nil, util.StatusWrap(err, "Invalid lease validation context")
		}
	}

	watermark, obtainedAt := s.getWatermark()
	response := object.Watermark_builder{
		ObtainedAt: timestamppb.New(obtainedAt),
	}.Build()
	if !watermark.IsZero() {
		response.SetWatermark(timestamppb.New(watermark))
	}
	return object.GetWatermarkResponse_builder{
		Watermark:   response,
		Incarnation: s.clusterWatermark.GetIncarnation(),
	}.Build(), nil
}
