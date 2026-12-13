package tag

import (
	"context"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type resolverServer struct {
	resolver         Resolver[object.Namespace]
	clusterWatermark *object.Watermark
	getKeyFilter     func() *tag_pb.KeyFilter
}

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

func (s *resolverServer) ResolveTag(ctx context.Context, request *tag_pb.ResolveTagRequest) (*tag_pb.ResolveTagResponse, error) {
	leaseValidationContext := request.GetLeaseValidationContext()
	if s.clusterWatermark != nil {
		if err := s.clusterWatermark.ProcessLeaseValidationContext(leaseValidationContext); err != nil {
			return nil, util.StatusWrap(err, "Invalid lease validation context")
		}
	} else if leaseValidationContext != nil {
		return nil, status.Error(codes.InvalidArgument, "This server is not a storage shard, and does not accept lease validation contexts")
	}

	namespace, err := object.NewNamespace(request.GetNamespace())
	if err != nil {
		return nil, util.StatusWrap(err, "Invalid namespace")
	}

	key, err := NewKeyFromProto(request.GetKey())
	if err != nil {
		return nil, err
	}

	var minimumTimestamp *time.Time
	if ts := request.GetMinimumTimestamp(); ts != nil {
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
