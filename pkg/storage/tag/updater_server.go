package tag

import (
	"context"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type updaterServer struct {
	updater          Updater[object.Namespace, []byte]
	clusterWatermark *object.Watermark
	verifySignatures bool
}

// NewUpdaterServer creates a gRPC server that is capable of creating or
// updating existing tags contained in the tag store. This is used by
// storage shards to accept updates from storage frontends.
//
// Requests are required to contain a lease validation context, which
// is processed by clusterWatermark.
//
// If verifySignatures is false, signatures of values are not verified
// before they are stored. This means that any party that is able to
// reach this server is able to store values that clients reject.
func NewUpdaterServer(updater Updater[object.Namespace, []byte], clusterWatermark *object.Watermark, verifySignatures bool) tag.UpdaterServer {
	return &updaterServer{
		updater:          updater,
		clusterWatermark: clusterWatermark,
		verifySignatures: verifySignatures,
	}
}

func (s *updaterServer) UpdateTag(ctx context.Context, request *tag.UpdateTagRequest) (*emptypb.Empty, error) {
	if err := s.clusterWatermark.ProcessLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
		return nil, util.StatusWrap(err, "Invalid lease validation context")
	}
	if err := s.updateTag(ctx, request.GetNamespace(), request.GetKey(), request.GetSignedValue(), request.GetLease()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// UpdateTags stores or updates tags that are sent over a stream.
// Operations are processed concurrently, and the result of each
// operation is returned as soon as it has completed.
func (s *updaterServer) UpdateTags(stream grpc.BidiStreamingServer[tag.UpdateTagsRequest, tag.UpdateTagsResponse]) error {
	return serveOperationStream(
		stream.Context(),
		stream.Recv,
		func(results []*tag.UpdateTagsResponse_Result) error {
			return stream.Send(tag.UpdateTagsResponse_builder{
				Results: results,
			}.Build())
		},
		func(request *tag.UpdateTagsRequest) ([]*tag.UpdateTagsRequest_Operation, []*tag.UpdateTagsResponse_Result) {
			operations := request.GetOperations()
			if err := s.clusterWatermark.ProcessLeaseValidationContext(request.GetLeaseValidationContext()); err != nil {
				errorStatus := status.Convert(util.StatusWrap(err, "Invalid lease validation context")).Proto()
				results := make([]*tag.UpdateTagsResponse_Result, 0, len(operations))
				for _, operation := range operations {
					results = append(results, tag.UpdateTagsResponse_Result_builder{
						Id:    operation.GetId(),
						Error: errorStatus,
					}.Build())
				}
				return nil, results
			}
			return operations, nil
		},
		func(operation *tag.UpdateTagsRequest_Operation) (time.Duration, bool) {
			if timeout := operation.GetTimeout(); timeout != nil {
				// An invalid timeout is clamped by
				// AsDuration(). A negative one causes
				// the operation to fail immediately.
				return timeout.AsDuration(), true
			}
			return 0, false
		},
		func(ctx context.Context, operation *tag.UpdateTagsRequest_Operation) *tag.UpdateTagsResponse_Result {
			result := tag.UpdateTagsResponse_Result_builder{
				Id: operation.GetId(),
			}.Build()
			if err := s.updateTag(ctx, operation.GetNamespace(), operation.GetKey(), operation.GetSignedValue(), operation.GetLease()); err != nil {
				result.SetError(status.Convert(err).Proto())
			}
			return result
		},
	)
}

// updateTag stores or updates a single tag, after the lease validation
// context has been processed.
func (s *updaterServer) updateTag(ctx context.Context, namespaceMessage *object_pb.Namespace, keyMessage *tag.Key, signedValueMessage *tag.SignedValue, lease []byte) error {
	namespace, err := object.NewNamespace(namespaceMessage)
	if err != nil {
		return util.StatusWrap(err, "Invalid namespace")
	}

	key, err := NewKeyFromProto(keyMessage)
	if err != nil {
		return util.StatusWrap(err, "Invalid key")
	}

	var signedValue SignedValue
	if s.verifySignatures {
		signedValue, err = NewSignedValueFromProto(signedValueMessage, namespace.ReferenceFormat, key)
	} else {
		signedValue, err = NewSignedValueFromProtoWithoutVerification(signedValueMessage, namespace.ReferenceFormat)
	}
	if err != nil {
		return util.StatusWrap(err, "Invalid signed value")
	}

	return s.updater.UpdateTag(ctx, namespace, key, signedValue, lease)
}
