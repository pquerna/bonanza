package grpc

import (
	"context"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type resolver struct {
	client                       tag_pb.ResolverClient
	leaseValidationContextSource object.LeaseValidationContextSource
	verifySignatures             bool
}

// NewResolver creates a tag resolver that forwards all requests to
// resolve tags to a remote server using gRPC. The signatures of all
// values returned by the server are verified.
//
// If leaseValidationContextSource is provided, its value is attached to
// all requests. This should only be done by storage frontends, as it
// allows storage shards to validate leases of objects against the
// watermark of the cluster they are part of.
func NewResolver(client tag_pb.ResolverClient, leaseValidationContextSource object.LeaseValidationContextSource) tag.Resolver[object.Namespace] {
	return &resolver{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
		verifySignatures:             true,
	}
}

// NewStorageShardResolver creates a tag resolver that is used by
// storage frontends to forward requests to storage shards. It is
// identical to NewResolver, except that verification of signatures of
// values returned by storage shards can be disabled. This may only be
// done by storage frontends that trust their storage shards, and whose
// clients verify the signatures of all values they consume. Storage
// frontends always provide a lease validation context source, which
// prevents this function from being used by clients of storage.
func NewStorageShardResolver(client tag_pb.ResolverClient, leaseValidationContextSource object.LeaseValidationContextSource, verifySignatures bool) tag.Resolver[object.Namespace] {
	if leaseValidationContextSource == nil {
		panic("Storage shard resolvers require a lease validation context source")
	}
	return &resolver{
		client:                       client,
		leaseValidationContextSource: leaseValidationContextSource,
		verifySignatures:             verifySignatures,
	}
}

func (d *resolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	keyMessage, err := key.ToProto()
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, util.StatusWrap(err, "Failed to marshal key")
	}
	var minimumTimestampMessage *timestamppb.Timestamp
	if minimumTimestamp != nil {
		minimumTimestampMessage = timestamppb.New(*minimumTimestamp)
	}

	request := tag_pb.ResolveTagRequest_builder{
		Namespace:        namespace.ToProto(),
		Key:              keyMessage,
		MinimumTimestamp: minimumTimestampMessage,
	}.Build()
	response, err := object.CallWithLeaseValidationContext(
		ctx,
		d.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*tag_pb.ResolveTagResponse, error) {
			request.SetLeaseValidationContext(leaseValidationContext)
			return d.client.ResolveTag(ctx, request)
		},
	)
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, err
	}

	var signedValue tag.SignedValue
	if d.verifySignatures {
		signedValue, err = tag.NewSignedValueFromProto(response.GetSignedValue(), namespace.ReferenceFormat, key)
	} else {
		signedValue, err = tag.NewSignedValueFromProtoWithoutVerification(response.GetSignedValue(), namespace.ReferenceFormat)
	}
	if err != nil {
		var badSignedValue tag.SignedValue
		return badSignedValue, false, util.StatusWrapWithCode(err, codes.Internal, "Received invalid signed value from server")
	}
	return signedValue, response.GetComplete(), nil
}
