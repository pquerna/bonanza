package grpc

import (
	"context"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type updateTagsTransport struct {
	stream grpc.BidiStreamingClient[tag_pb.UpdateTagsRequest, tag_pb.UpdateTagsResponse]
}

func (t updateTagsTransport) Send(leaseValidationContext *object_pb.LeaseValidationContext, operations []*tag_pb.UpdateTagsRequest_Operation) error {
	return t.stream.Send(tag_pb.UpdateTagsRequest_builder{
		LeaseValidationContext: leaseValidationContext,
		Operations:             operations,
	}.Build())
}

func (t updateTagsTransport) Recv() ([]*tag_pb.UpdateTagsResponse_Result, error) {
	response, err := t.stream.Recv()
	if err != nil {
		return nil, err
	}
	return response.GetResults(), nil
}

type streamingUpdater struct {
	client                       *operationStreamClient[*tag_pb.UpdateTagsRequest_Operation, *tag_pb.UpdateTagsResponse_Result]
	leaseValidationContextSource object.LeaseValidationContextSource
}

// NewStreamingUpdater creates a tag updater that forwards all requests
// to update tags to a storage shard using gRPC. It differs from
// NewUpdater() in that all operations are sent over a single
// UpdateTags() stream. See NewStreamingResolver() for details.
func NewStreamingUpdater(client tag_pb.UpdaterClient, leaseValidationContextSource object.LeaseValidationContextSource) tag.Updater[object.Namespace, []byte] {
	return &streamingUpdater{
		client: newOperationStreamClient(
			"UpdateTags",
			func(ctx context.Context) (operationStreamTransport[*tag_pb.UpdateTagsRequest_Operation, *tag_pb.UpdateTagsResponse_Result], error) {
				stream, err := client.UpdateTags(ctx)
				if err != nil {
					return nil, err
				}
				return updateTagsTransport{stream: stream}, nil
			},
			func(operation *tag_pb.UpdateTagsRequest_Operation, id uint64) { operation.SetId(id) },
			func(operation *tag_pb.UpdateTagsRequest_Operation, timeout *durationpb.Duration) {
				operation.SetTimeout(timeout)
			},
			func(result *tag_pb.UpdateTagsResponse_Result) uint64 { return result.GetId() },
		),
		leaseValidationContextSource: leaseValidationContextSource,
	}
}

func (u *streamingUpdater) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) error {
	keyMessage, err := key.ToProto()
	if err != nil {
		return util.StatusWrap(err, "Failed to marshal key")
	}

	_, err = object.CallWithLeaseValidationContext(
		ctx,
		u.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (struct{}, error) {
			result, err := u.client.perform(
				ctx,
				tag_pb.UpdateTagsRequest_Operation_builder{
					Namespace:   namespace.ToProto(),
					Key:         keyMessage,
					SignedValue: value.ToProto(),
					Lease:       lease,
				}.Build(),
				leaseValidationContext,
			)
			if err != nil {
				return struct{}{}, err
			}
			if result.HasError() {
				err := status.ErrorProto(result.GetError())
				if status.Code(err) == codes.OK {
					return struct{}{}, status.Error(codes.Internal, "Server returned an error result without an error code")
				}
				return struct{}{}, err
			}
			return struct{}{}, nil
		},
	)
	return err
}
