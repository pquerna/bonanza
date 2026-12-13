package tag

import (
	"context"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type resolverServer struct {
	resolver         Resolver[object.Namespace]
	clusterWatermark *object.Watermark
	getKeyFilter     func() *tag_pb.KeyFilter
	getStorageState  StorageStateGetter
}

// StorageStateGetter is called by the resolver server of storage
// frontends to obtain the state of storage that is returned by
// GetStorageState().
type StorageStateGetter func(ctx context.Context) (*tag_pb.GetStorageStateResponse, error)

// NewResolverServer creates a gRPC server that is capable of resolving
// tags to an object.
//
// Storage shards provide a clusterWatermark, in which case requests are
// required to contain a lease validation context, which is processed by
// it. Storage frontends leave clusterWatermark unset, in which case
// requests containing a lease validation context are rejected. Such
// requests indicate that the storage frontend is misconfigured to
// forward requests to another storage frontend, instead of storage
// shards.
//
// Storage shards that maintain a Bloom filter of the keys of the tags
// they store may provide getKeyFilter, which is used to implement
// GetKeyFilter().
func NewResolverServer(resolver Resolver[object.Namespace], clusterWatermark *object.Watermark, getKeyFilter func() *tag_pb.KeyFilter) tag_pb.ResolverServer {
	return &resolverServer{
		resolver:         resolver,
		clusterWatermark: clusterWatermark,
		getKeyFilter:     getKeyFilter,
	}
}

func (s *resolverServer) GetKeyFilter(ctx context.Context, request *emptypb.Empty) (*tag_pb.KeyFilter, error) {
	if s.getKeyFilter == nil {
		return nil, status.Error(codes.Unimplemented, "This server does not maintain a key filter")
	}
	return s.getKeyFilter(), nil
}

// NewResolverServerWithStorageState is identical to NewResolverServer,
// except that the resulting server also provides GetStorageState()
// instead of GetKeyFilter(). This should be used by storage frontends.
func NewResolverServerWithStorageState(resolver Resolver[object.Namespace], clusterWatermark *object.Watermark, getStorageState StorageStateGetter) tag_pb.ResolverServer {
	return &resolverServer{
		resolver:         resolver,
		clusterWatermark: clusterWatermark,
		getStorageState:  getStorageState,
	}
}

func (s *resolverServer) GetStorageState(ctx context.Context, request *emptypb.Empty) (*tag_pb.GetStorageStateResponse, error) {
	if s.getStorageState == nil {
		return nil, status.Error(codes.Unimplemented, "This server is not a storage frontend, and does not provide the state of storage")
	}
	return s.getStorageState(ctx)
}

func (s *resolverServer) processLeaseValidationContext(leaseValidationContext *object_pb.LeaseValidationContext) error {
	if s.clusterWatermark != nil {
		if err := s.clusterWatermark.ProcessLeaseValidationContext(leaseValidationContext); err != nil {
			return util.StatusWrap(err, "Invalid lease validation context")
		}
	} else if leaseValidationContext != nil {
		return status.Error(codes.InvalidArgument, "This server is not a storage shard, and does not accept lease validation contexts")
	}
	return nil
}

func (s *resolverServer) ResolveTag(ctx context.Context, request *tag_pb.ResolveTagRequest) (*tag_pb.ResolveTagResponse, error) {
	if err := s.processLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
		return nil, err
	}
	return s.resolveTag(ctx, request.GetNamespace(), request.GetKey(), request.GetMinimumTimestamp())
}

// ResolveTags resolves tags that are sent over a stream. Operations
// are processed concurrently, and the result of each operation is
// returned as soon as it has completed.
func (s *resolverServer) ResolveTags(stream grpc.BidiStreamingServer[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse]) error {
	return serveOperationStream(
		stream.Context(),
		stream.Recv,
		func(results []*tag_pb.ResolveTagsResponse_Result) error {
			return stream.Send(tag_pb.ResolveTagsResponse_builder{
				Results: results,
			}.Build())
		},
		func(request *tag_pb.ResolveTagsRequest) ([]*tag_pb.ResolveTagsRequest_Operation, []*tag_pb.ResolveTagsResponse_Result) {
			operations := request.GetOperations()
			if err := s.processLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
				errorStatus := status.Convert(err).Proto()
				results := make([]*tag_pb.ResolveTagsResponse_Result, 0, len(operations))
				for _, operation := range operations {
					results = append(results, tag_pb.ResolveTagsResponse_Result_builder{
						Id:    operation.GetId(),
						Error: errorStatus,
					}.Build())
				}
				return nil, results
			}
			return operations, nil
		},
		func(operation *tag_pb.ResolveTagsRequest_Operation) (time.Duration, bool) {
			if timeout := operation.GetTimeout(); timeout != nil {
				// An invalid timeout is clamped by
				// AsDuration(). A negative one causes
				// the operation to fail immediately.
				return timeout.AsDuration(), true
			}
			return 0, false
		},
		func(ctx context.Context, operation *tag_pb.ResolveTagsRequest_Operation) *tag_pb.ResolveTagsResponse_Result {
			response, err := s.resolveTag(ctx, operation.GetNamespace(), operation.GetKey(), operation.GetMinimumTimestamp())
			if err != nil {
				return tag_pb.ResolveTagsResponse_Result_builder{
					Id:    operation.GetId(),
					Error: status.Convert(err).Proto(),
				}.Build()
			}
			return tag_pb.ResolveTagsResponse_Result_builder{
				Id:       operation.GetId(),
				Resolved: response,
			}.Build()
		},
	)
}

// resolveTag resolves a single tag, after the lease validation context
// has been processed.
func (s *resolverServer) resolveTag(ctx context.Context, namespaceMessage *object_pb.Namespace, keyMessage *tag_pb.Key, minimumTimestampMessage *timestamppb.Timestamp) (*tag_pb.ResolveTagResponse, error) {
	namespace, err := object.NewNamespace(namespaceMessage)
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid namespace")
	}

	key, err := NewKeyFromProto(keyMessage)
	if err != nil {
		return nil, err
	}

	var minimumTimestamp *time.Time
	if ts := minimumTimestampMessage; ts != nil {
		if err := ts.CheckValid(); err != nil {
			return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid minimum timestamp")
		}
		v := ts.AsTime()
		minimumTimestamp = &v
	}

	signedValue, complete, err := s.resolver.ResolveTag(ctx, namespace, key, minimumTimestamp)
	if err != nil {
		return nil, err
	}
	return tag_pb.ResolveTagResponse_builder{
		SignedValue: signedValue.ToProto(),
		Complete:    complete,
	}.Build(), nil
}
