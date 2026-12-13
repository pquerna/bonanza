package grpc

import (
	"context"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type resolveTagsTransport struct {
	stream grpc.BidiStreamingClient[tag_pb.ResolveTagsRequest, tag_pb.ResolveTagsResponse]
}

func (t resolveTagsTransport) Send(leaseValidationContext *object_pb.LeaseValidationContext, operations []*tag_pb.ResolveTagsRequest_Operation) error {
	return t.stream.Send(tag_pb.ResolveTagsRequest_builder{
		LeaseValidationContext: leaseValidationContext,
		Operations:             operations,
	}.Build())
}

func (t resolveTagsTransport) Recv() ([]*tag_pb.ResolveTagsResponse_Result, error) {
	response, err := t.stream.Recv()
	if err != nil {
		return nil, err
	}
	return response.GetResults(), nil
}

type streamingResolver struct {
	client                       *operationStreamClient[*tag_pb.ResolveTagsRequest_Operation, *tag_pb.ResolveTagsResponse_Result]
	leaseValidationContextSource object.LeaseValidationContextSource
	verifySignatures             bool
}

// NewStreamingResolver creates a tag resolver that forwards all
// requests to resolve tags to a remote server using gRPC. It differs
// from NewResolver() in that all operations are sent over a single
// ResolveTags() stream, which is created when needed. Operations that
// are issued while previous ones are being sent are combined into a
// single message, and each caller receives its result as soon as the
// server has completed that operation.
//
// See NewResolver() for the meaning of verifySignatures.
func NewStreamingResolver(client tag_pb.ResolverClient, leaseValidationContextSource object.LeaseValidationContextSource, verifySignatures bool) tag.Resolver[object.Namespace] {
	return &streamingResolver{
		client: newOperationStreamClient(
			"ResolveTags",
			func(ctx context.Context) (operationStreamTransport[*tag_pb.ResolveTagsRequest_Operation, *tag_pb.ResolveTagsResponse_Result], error) {
				stream, err := client.ResolveTags(ctx)
				if err != nil {
					return nil, err
				}
				return resolveTagsTransport{stream: stream}, nil
			},
			func(operation *tag_pb.ResolveTagsRequest_Operation, id uint64) { operation.SetId(id) },
			func(operation *tag_pb.ResolveTagsRequest_Operation, timeout *durationpb.Duration) {
				operation.SetTimeout(timeout)
			},
			func(result *tag_pb.ResolveTagsResponse_Result) uint64 { return result.GetId() },
		),
		leaseValidationContextSource: leaseValidationContextSource,
		verifySignatures:             verifySignatures,
	}
}

func (r *streamingResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	var badSignedValue tag.SignedValue
	keyMessage, err := key.ToProto()
	if err != nil {
		return badSignedValue, false, util.StatusWrap(err, "Failed to marshal key")
	}
	var minimumTimestampMessage *timestamppb.Timestamp
	if minimumTimestamp != nil {
		minimumTimestampMessage = timestamppb.New(*minimumTimestamp)
	}

	response, err := object.CallWithLeaseValidationContext(
		ctx,
		r.leaseValidationContextSource,
		func(leaseValidationContext *object_pb.LeaseValidationContext) (*tag_pb.ResolveTagResponse, error) {
			// A new message is created for every attempt,
			// as the previous one may still be in use by
			// the stream.
			result, err := r.client.perform(
				ctx,
				tag_pb.ResolveTagsRequest_Operation_builder{
					Namespace:        namespace.ToProto(),
					Key:              keyMessage,
					MinimumTimestamp: minimumTimestampMessage,
				}.Build(),
				leaseValidationContext,
			)
			if err != nil {
				return nil, err
			}
			switch result.WhichType() {
			case tag_pb.ResolveTagsResponse_Result_Resolved_case:
				return result.GetResolved(), nil
			case tag_pb.ResolveTagsResponse_Result_Error_case:
				err := status.ErrorProto(result.GetError())
				if status.Code(err) == codes.OK {
					return nil, status.Error(codes.Internal, "Server returned an error result without an error code")
				}
				return nil, err
			default:
				return nil, status.Error(codes.Internal, "Server returned a result of an unknown type")
			}
		},
	)
	if err != nil {
		return badSignedValue, false, err
	}

	var signedValue tag.SignedValue
	if r.verifySignatures {
		signedValue, err = tag.NewSignedValueFromProto(response.GetSignedValue(), namespace.ReferenceFormat, key)
	} else {
		signedValue, err = tag.NewSignedValueFromProtoWithoutVerification(response.GetSignedValue(), namespace.ReferenceFormat)
	}
	if err != nil {
		return badSignedValue, false, util.StatusWrapWithCode(err, codes.Internal, "Received invalid signed value from server")
	}
	return signedValue, response.GetComplete(), nil
}
