package grpc

import (
	"context"
	"io"
	"math"
	"runtime"
	"sync"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

var (
	operationStreamClientPrometheusMetrics sync.Once

	operationStreamClientOperationsSent = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "grpc_stream_operations_sent_total",
			Help:      "Number of operations that were sent over streams of tag operations.",
		},
		[]string{"method"},
	)
	operationStreamClientMessagesSent = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "tag",
			Name:      "grpc_stream_messages_sent_total",
			Help:      "Number of messages that were sent over streams of tag operations.",
		},
		[]string{"method"},
	)
)

// maximumOperationsPerMessage is the maximum number of operations that
// are combined into a single message. Operations on tags are small, so
// this keeps messages well below gRPC's maximum message size.
const maximumOperationsPerMessage = 1024

// operationStreamTransport is a stream of operations that has been
// opened against a server.
type operationStreamTransport[TOperation, TResult any] interface {
	Send(leaseValidationContext *object_pb.LeaseValidationContext, operations []TOperation) error
	Recv() ([]TResult, error)
}

// operationStreamClient sends operations over a single stream, which
// is created when needed, and matches results with operations by
// identifier. It is identical in structure to the client side of
// bonanza.storage.object.Uploader.UploadObjects():
//
//   - Operations are sent as soon as possible. Operations that are
//     issued while previous ones are being sent are combined into a
//     single message.
//
//   - Every caller waits for the result of its own operation only.
//     As the stream is shared, the deadline of the caller is sent
//     along with the operation as a timeout, allowing the server to
//     stop processing it once the caller is no longer waiting.
//
//   - If the stream fails, all pending operations fail, and a new
//     stream is created for subsequent operations.
type operationStreamClient[TOperation, TResult any] struct {
	open        func(ctx context.Context) (operationStreamTransport[TOperation, TResult], error)
	setID       func(TOperation, uint64)
	setTimeout  func(TOperation, *durationpb.Duration)
	getResultID func(TResult) uint64

	operationsSent prometheus.Counter
	messagesSent   prometheus.Counter

	lock    sync.Mutex
	stream  *operationStream[TOperation, TResult]
	opening *operationStreamOpening
}

// operationStreamOpening is the state of a stream that is being
// created. Streams are created in the background, so that callers can
// stop waiting for it when their context is done, and so that the
// client's lock is not held while doing so.
type operationStreamOpening struct {
	done chan struct{}
	err  error
}

func newOperationStreamClient[TOperation, TResult any](
	method string,
	open func(ctx context.Context) (operationStreamTransport[TOperation, TResult], error),
	setID func(TOperation, uint64),
	setTimeout func(TOperation, *durationpb.Duration),
	getResultID func(TResult) uint64,
) *operationStreamClient[TOperation, TResult] {
	operationStreamClientPrometheusMetrics.Do(func() {
		prometheus.MustRegister(operationStreamClientOperationsSent)
		prometheus.MustRegister(operationStreamClientMessagesSent)
	})
	return &operationStreamClient[TOperation, TResult]{
		open:        open,
		setID:       setID,
		setTimeout:  setTimeout,
		getResultID: getResultID,

		operationsSent: operationStreamClientOperationsSent.WithLabelValues(method),
		messagesSent:   operationStreamClientMessagesSent.WithLabelValues(method),
	}
}

// operationTimeoutGranularity is the granularity at which timeouts of
// operations are sent to the server.
//
// The exact remaining time of a caller's deadline reveals more than the
// server needs, such as when the caller started waiting and how long
// the operation spent queued in the client. The server only needs the
// timeout to stop processing operations nobody waits for, so that they
// don't occupy workers indefinitely. Whole seconds suffice for that:
// deadlines of RPCs are commonly seconds or more, and an operation
// whose caller has given up occupies its worker for less than a second
// longer than it would have with an exact timeout.
const operationTimeoutGranularity = time.Second

// roundUpOperationTimeout rounds the timeout of an operation up to a
// multiple of operationTimeoutGranularity. Rounding up ensures that the
// server never gives up on an operation before its caller does. A
// deadline that has already passed yields a zero timeout, causing the
// server to fail the operation immediately.
func roundUpOperationTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	if remainder := timeout % operationTimeoutGranularity; remainder != 0 {
		if timeout > math.MaxInt64-operationTimeoutGranularity {
			return timeout - remainder
		}
		timeout += operationTimeoutGranularity - remainder
	}
	return timeout
}

// pendingOperation is an operation that has been queued for
// transmission over a stream, and for which no result has been received
// yet.
type pendingOperation[TOperation, TResult any] struct {
	ctx                    context.Context
	id                     uint64
	operation              TOperation
	leaseValidationContext *object_pb.LeaseValidationContext

	done   chan struct{}
	result TResult
	err    error
}

// operationStream is the state of a single stream. Fields other than
// transport and cancel are protected by the client's lock.
type operationStream[TOperation, TResult any] struct {
	client    *operationStreamClient[TOperation, TResult]
	transport operationStreamTransport[TOperation, TResult]
	cancel    context.CancelFunc

	nextID  uint64
	pending map[uint64]*pendingOperation[TOperation, TResult]
	queue   []*pendingOperation[TOperation, TResult]
	sending bool
	failed  bool
}

// perform sends a single operation over the stream, and waits for its
// result.
func (c *operationStreamClient[TOperation, TResult]) perform(ctx context.Context, operation TOperation, leaseValidationContext *object_pb.LeaseValidationContext) (TResult, error) {
	var badResult TResult
	p := &pendingOperation[TOperation, TResult]{
		ctx:                    ctx,
		operation:              operation,
		leaseValidationContext: leaseValidationContext,
		done:                   make(chan struct{}),
	}
	if deadline, ok := ctx.Deadline(); ok {
		// The timeout is computed before the operation is
		// queued, and rounded up, so the server may give up
		// slightly later than the caller. That is harmless, as
		// the caller stops waiting at its own deadline.
		c.setTimeout(operation, durationpb.New(roundUpOperationTimeout(time.Until(deadline))))
	}

	c.lock.Lock()
	for c.stream == nil {
		opening := c.opening
		if opening == nil {
			opening = &operationStreamOpening{done: make(chan struct{})}
			c.opening = opening
			go c.openStream(opening)
		}
		c.lock.Unlock()
		select {
		case <-opening.done:
		case <-ctx.Done():
			return badResult, util.StatusFromContext(ctx)
		}
		if opening.err != nil {
			return badResult, opening.err
		}
		// The stream may already have failed in the meantime,
		// in which case another one is created.
		c.lock.Lock()
	}
	s := c.stream

	// Results are matched with operations by identifier.
	p.id = s.nextID
	s.nextID++
	c.setID(operation, p.id)
	s.pending[p.id] = p
	s.queue = append(s.queue, p)
	if !s.sending {
		s.sending = true
		go s.sendQueued()
	}
	c.lock.Unlock()

	select {
	case <-p.done:
		return p.result, p.err
	case <-ctx.Done():
		// The operation may still be sent. This is harmless,
		// as operations are idempotent.
		return badResult, util.StatusFromContext(ctx)
	}
}

// openStream creates a new stream in the background. Upon success, the
// stream is used by subsequent operations.
func (c *operationStreamClient[TOperation, TResult]) openStream(opening *operationStreamOpening) {
	// Use a context that is independent of the caller, as the
	// stream is shared by all operations.
	streamCtx, cancel := context.WithCancel(context.Background())
	transport, err := c.open(streamCtx)

	c.lock.Lock()
	c.opening = nil
	if err == nil {
		s := &operationStream[TOperation, TResult]{
			client:    c,
			transport: transport,
			cancel:    cancel,
			pending:   map[uint64]*pendingOperation[TOperation, TResult]{},
		}
		c.stream = s
		go s.receiveResults()
	} else {
		cancel()
		opening.err = err
	}
	c.lock.Unlock()
	close(opening.done)
}

// sendQueued sends messages containing queued operations, until the
// queue is empty.
func (s *operationStream[TOperation, TResult]) sendQueued() {
	c := s.client
	for {
		// Let goroutines that are about to queue operations do
		// so first, so that they are sent in the same message.
		runtime.Gosched()

		c.lock.Lock()
		if s.failed {
			c.lock.Unlock()
			return
		}

		// Combine queued operations that use the same lease
		// validation context into a single message.
		var leaseValidationContext *object_pb.LeaseValidationContext
		var operations []TOperation
		for len(s.queue) > 0 {
			p := s.queue[0]
			if p.ctx.Err() != nil {
				// Caller is no longer waiting.
				s.queue = s.queue[1:]
				delete(s.pending, p.id)
				continue
			}
			if len(operations) > 0 && (p.leaseValidationContext != leaseValidationContext || len(operations) >= maximumOperationsPerMessage) {
				break
			}
			s.queue = s.queue[1:]
			leaseValidationContext = p.leaseValidationContext
			operations = append(operations, p.operation)
		}
		if len(s.queue) == 0 {
			// Release the memory of the backing array.
			s.queue = nil
		}
		if len(operations) == 0 {
			s.sending = false
			c.lock.Unlock()
			return
		}
		c.lock.Unlock()

		c.operationsSent.Add(float64(len(operations)))
		c.messagesSent.Inc()
		if err := s.transport.Send(leaseValidationContext, operations); err != nil {
			// The reason of the failure is returned by
			// Recv(), which causes all pending operations
			// to fail. Make sure no new operations are
			// queued in the meantime.
			c.lock.Lock()
			s.detachLocked()
			c.lock.Unlock()
			return
		}
	}
}

// receiveResults receives results of operations from the stream, until
// the stream fails.
func (s *operationStream[TOperation, TResult]) receiveResults() {
	c := s.client
	for {
		results, err := s.transport.Recv()
		if err != nil {
			if err == io.EOF {
				err = status.Error(codes.Unavailable, "Server closed the stream")
			}
			s.fail(err)
			return
		}

		c.lock.Lock()
		for _, result := range results {
			id := c.getResultID(result)
			p, ok := s.pending[id]
			if !ok {
				c.lock.Unlock()
				s.fail(status.Errorf(codes.Internal, "Server returned a result for operation %d, which is not pending", id))
				return
			}
			delete(s.pending, id)
			p.result = result
			close(p.done)
		}
		c.lock.Unlock()
	}
}

// detachLocked ensures that no further operations are queued on the
// stream. Subsequent operations cause a new stream to be created.
func (s *operationStream[TOperation, TResult]) detachLocked() {
	s.failed = true
	if s.client.stream == s {
		s.client.stream = nil
	}
}

// fail causes all pending operations to fail, and closes the stream.
func (s *operationStream[TOperation, TResult]) fail(err error) {
	err = util.StatusWrap(err, "Stream of operations failed")
	c := s.client
	c.lock.Lock()
	s.detachLocked()
	for _, p := range s.pending {
		p.err = err
		close(p.done)
	}
	s.pending = nil
	s.queue = nil
	c.lock.Unlock()
	s.cancel()
}
