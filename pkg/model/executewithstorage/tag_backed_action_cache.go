package executewithstorage

import (
	"context"
	"crypto/ecdh"
	"crypto/x509"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_parser "bonanza.build/pkg/model/parser"
	model_tag "bonanza.build/pkg/model/tag"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_executewithstorage_pb "bonanza.build/pkg/proto/model/executewithstorage"
	model_tag_pb "bonanza.build/pkg/proto/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tagBackedActionCache[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	tagStore           model_tag.BoundStore[TReference]
	objectManager      model_core.ObjectManager[TReference, TMetadata]
	referenceFormat    object.ReferenceFormat
	signaturePublicKey []byte
	entryEncoders      protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	entryEncoder       model_encoding.KeyedBinaryEncoder
	entryReader        model_parser.MessageObjectReader[TReference, model_executewithstorage_pb.ActionResultCacheEntryView]
}

// NewTagBackedActionCache creates an ActionCache that stores results of
// actions in the Tag Store. The key of each tag is derived from an
// ActionResultTagKeyData message, while its value refers to an
// ActionResultCacheEntry object.
//
// The tag key purposefully does not contain any parameters of the
// client that are unrelated to the action itself (e.g., parameters
// that control the shape of bonanza_builder's evaluation cache). This
// allows results to be reused after such parameters change.
func NewTagBackedActionCache[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	tagStore model_tag.BoundStore[TReference],
	objectManager model_core.ObjectManager[TReference, TMetadata],
	referenceFormat object.ReferenceFormat,
	signaturePKIXPublicKey []byte,
	entryEncoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView],
	entryEncoder model_encoding.KeyedBinaryEncoder,
	entryReader model_parser.MessageObjectReader[TReference, model_executewithstorage_pb.ActionResultCacheEntryView],
) ActionCache[TReference] {
	return &tagBackedActionCache[TReference, TMetadata]{
		tagStore:           tagStore,
		objectManager:      objectManager,
		referenceFormat:    referenceFormat,
		signaturePublicKey: signaturePKIXPublicKey,
		entryEncoders:      entryEncoders,
		entryEncoder:       entryEncoder,
		entryReader:        entryReader,
	}
}

func (rc *tagBackedActionCache[TReference, TMetadata]) getTagKeyHash(
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
) (model_tag.DecodableKeyHash, error) {
	platformPKIXPublicKey, err := x509.MarshalPKIXPublicKey(platformECDHPublicKey)
	if err != nil {
		return model_tag.DecodableKeyHash{}, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to marshal platform public key")
	}
	tagKeyData, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_executewithstorage_pb.ActionResultTagKeyDataView] {
		tagKeyData := (&model_executewithstorage_pb.ActionResultTagKeyDataBuilder{}).
			SetCommonTagKeyData(
				(&model_tag_pb.CommonKeyDataBuilder{}).
					SetSignaturePublicKey(rc.signaturePublicKey).
					SetReferenceFormat(rc.referenceFormat.ToProto()).
					SetObjectEncoders(protorecord.NewEmbedded(rc.entryEncoders, func(int) *int { panic("binary encoder configurations cannot contain links") })).
					Build(),
			).
			SetPlatformPkixPublicKey(platformPKIXPublicKey).
			SetActionEncoders(protorecord.NewEmbedded(action.Encoders, func(int) *int { panic("binary encoder configurations cannot contain links") })).
			SetActionType(action.Type.Built())
		if action.Reference != nil {
			tagKeyData.SetActionReference(patcher.AddDecodableReference(
				model_core.CopyDecodable(
					*action.Reference,
					model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
						LocalReference: action.Reference.Value.GetLocalReference(),
					},
				),
			).Build())
		}
		if executionTimeout := actionAdditionalData.GetExecutionTimeout(); executionTimeout != nil {
			tagKeyData.SetExecutionTimeout(wellknown.NewDurationBuilderFromProto(executionTimeout).Build())
		}
		return tagKeyData.Build()
	}))
	return model_tag.NewDecodableKeyHash(tagKeyData, rc.entryReader.GetDecodingParametersSizeBytes())
}

func (rc *tagBackedActionCache[TReference, TMetadata]) GetActionResult(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
) (*model_core.Decodable[TReference], bool, error) {
	tagKeyHash, err := rc.getTagKeyHash(platformECDHPublicKey, action, actionAdditionalData)
	if err != nil {
		return nil, false, err
	}
	entryReference, err := model_tag.ResolveDecodableTag(ctx, rc.tagStore, tagKeyHash)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, false, nil
		}
		return nil, false, util.StatusWrap(err, "Failed to resolve tag")
	}
	entry, err := rc.entryReader.ReadObject(ctx, entryReference)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, false, nil
		}
		return nil, false, util.StatusWrap(err, "Failed to read cache entry")
	}
	resultReference := entry.Message.GetResultReference()
	if !resultReference.IsSet() {
		return nil, true, nil
	}
	flattenedResultReference, err := model_core.FlattenDecodableReference(model_core.Nested(entry, resultReference))
	if err != nil {
		return nil, false, util.StatusWrap(err, "Invalid result reference in cache entry")
	}
	return &flattenedResultReference, true, nil
}

func (rc *tagBackedActionCache[TReference, TMetadata]) UpdateActionResult(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReference *model_core.Decodable[TReference],
) error {
	// As objects cannot be empty, there is no way to store an
	// entry for an action that yielded an empty result. Such
	// actions are simply not cached.
	if resultReference == nil {
		return nil
	}
	tagKeyHash, err := rc.getTagKeyHash(platformECDHPublicKey, action, actionAdditionalData)
	if err != nil {
		return err
	}
	createdEntry, err := model_core.NewKeyedMessageObjectWriter[TMetadata, model_executewithstorage_pb.ActionResultCacheEntryView](rc.referenceFormat, rc.entryEncoder).EncodeObject(
		model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_executewithstorage_pb.ActionResultCacheEntryBuilder {
			return (&model_executewithstorage_pb.ActionResultCacheEntryBuilder{}).
				SetResultReference(patcher.AddDecodableReference(
					model_core.CopyDecodable(
						*resultReference,
						model_core.CaptureExistingObject(rc.objectManager, resultReference.Value),
					),
				).Build())
		})),
		tagKeyHash.GetDecodingParameters(),
	)
	if err != nil {
		return util.StatusWrap(err, "Failed to create cache entry")
	}
	capturedEntry, err := createdEntry.Capture(ctx, rc.objectManager)
	if err != nil {
		return util.StatusWrap(err, "Failed to capture cache entry")
	}
	return rc.tagStore.UpdateTag(ctx, tagKeyHash.Value, rc.objectManager.ReferenceObject(capturedEntry))
}
