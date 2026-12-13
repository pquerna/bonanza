package evaluation

import (
	"context"
	"crypto/ecdh"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// PROTOTYPE: a FanOutBatchRunner that submits batches of units to other
// builders through the scheduler (fanout-design.md §4.2).
//
// Every run of a batch is an evaluation Action that has the same
// overrides and chunking parameters as the coordinator's action, the
// units of the batch as its requested keys, and fan_out set. It is
// executed on the builder platform. The builder that picks it up
// evaluates it as a task: it never waits for other builders, and
// returns the units it needs in Result.needed_keys.

// RemoteFanOutBatchRunner runs batches of units on other builders.
type RemoteFanOutBatchRunner struct {
	client           remoteexecution.Client[*model_executewithstorage.Action[buffered.Reference], *model_core.Decodable[buffered.Reference], *model_core.Decodable[buffered.Reference]]
	builderPublicKey *ecdh.PublicKey
	actionEncoders   protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
	objectManager    model_core.ObjectManager[buffered.Reference, buffered.ReferenceMetadata]
	actionWriter     model_core.MessageObjectWriter[buffered.ReferenceMetadata, model_evaluation_pb.ActionView]
	resultReader     model_parser.MessageObjectReader[buffered.Reference, model_evaluation_pb.ResultView]
	// The coordinator's action, from which the overrides and
	// chunking parameters are copied.
	coordinatorAction model_core.Message[model_evaluation_pb.ActionView, buffered.Reference]
}

var _ FanOutBatchRunner[buffered.Reference] = (*RemoteFanOutBatchRunner)(nil)

// RunBatch submits a batch of units as an evaluation action with
// fan_out set, and waits for its result.
func (r *RemoteFanOutBatchRunner) RunBatch(ctx context.Context, batch FanOutBatch[buffered.Reference]) (FanOutBatchResult[buffered.Reference], error) {
	coordinatorAction := r.coordinatorAction
	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[buffered.ReferenceMetadata]) (*model_evaluation_pb.ActionBuilder, error) {
		requestedKeys := make([]protorecord.Built[model_evaluation_pb.KeysView], 0, len(batch.Keys))
		for _, key := range batch.Keys {
			requestedKeys = append(requestedKeys, (&model_evaluation_pb.KeysBuilder{}).
				SetLeaf(model_core.EmbedTopLevelAny(patcher, r.objectManager, key).Build()).
				Build())
		}

		fanOut := &model_evaluation_pb.FanOutBuilder{}
		var failedKeys []protorecord.Built[model_evaluation_pb.FanOut_FailedKeyView]
		for _, failedKey := range batch.FailedKeys {
			failedKeys = append(failedKeys, (&model_evaluation_pb.FanOut_FailedKeyBuilder{}).
				SetKey(model_core.EmbedTopLevelAny(patcher, r.objectManager, failedKey.Key).Build()).
				SetFailure((&model_evaluation_pb.Result_FailureBuilder{}).
					SetStatus(wellknown.NewStatusBuilderFromProto(status.Convert(failedKey.Err).Proto()).Build()).
					Build()).
				Build())
		}
		if len(failedKeys) > 0 {
			fanOut.SetFailedKeys(protorecord.BuildRepeatedMessage(failedKeys...))
		}
		var localKeys []protorecord.Built[model_core_pb.AnyView]
		for _, key := range batch.LocalKeys {
			localKeys = append(localKeys, model_core.EmbedTopLevelAny(patcher, r.objectManager, key).Build())
		}
		if len(localKeys) > 0 {
			fanOut.SetLocalKeys(protorecord.BuildRepeatedMessage(localKeys...))
		}

		return (&model_evaluation_pb.ActionBuilder{}).
			SetOverridesReference(model_core.Patch(r.objectManager, model_core.Nested(coordinatorAction, coordinatorAction.Message.GetOverridesReference())).Merge(patcher)).
			SetRequestedKeys(protorecord.BuildRepeatedMessage(requestedKeys...)).
			SetChunkingParameters(model_core.Patch(r.objectManager, model_core.Nested(coordinatorAction, coordinatorAction.Message.GetChunkingParameters())).Merge(patcher)).
			SetFanOut(fanOut.Build()), nil
	})
	if err != nil {
		return FanOutBatchResult[buffered.Reference]{}, err
	}
	capturedAction, err := r.actionWriter.WriteObject(ctx, r.objectManager, model_core.BuildPatched(action))
	if err != nil {
		return FanOutBatchResult[buffered.Reference]{}, err
	}
	actionReference := model_core.CopyDecodable(capturedAction, r.objectManager.ReferenceObject(capturedAction.Value))

	var resultReference *model_core.Decodable[buffered.Reference]
	var errRun error
	for range r.client.RunAction(
		ctx,
		r.builderPublicKey,
		&model_executewithstorage.Action[buffered.Reference]{
			Reference: &actionReference,
			Encoders:  r.actionEncoders,
			Type:      actionObjectType,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			ExecutionTimeout: &durationpb.Duration{Seconds: int64((24 * time.Hour).Seconds())},
		}.Build(),
		&resultReference,
		&errRun,
	) {
		// Progress of tasks is not forwarded.
	}
	if errRun != nil {
		return FanOutBatchResult[buffered.Reference]{}, errRun
	}
	if resultReference == nil {
		// An empty result: all keys were evaluated.
		return FanOutBatchResult[buffered.Reference]{}, nil
	}
	result, err := r.resultReader.ReadObject(ctx, *resultReference)
	if err != nil {
		return FanOutBatchResult[buffered.Reference]{}, err
	}
	if failure := result.Message.GetFailure(); failure.IsSet() {
		return FanOutBatchResult[buffered.Reference]{
			Failure: status.FromProto(failure.GetStatus().ToProto()).Err(),
		}, nil
	}
	var batchResult FanOutBatchResult[buffered.Reference]
	for _, neededKey := range result.Message.GetNeededKeys().All() {
		key, err := model_core.FlattenAny(model_core.Nested(result, neededKey.GetKey()))
		if err != nil {
			return FanOutBatchResult[buffered.Reference]{}, err
		}
		batchResult.NeededKeys = append(batchResult.NeededKeys, key)
	}
	return batchResult, nil
}

// newRemoteFanOutBatchRunner creates a RemoteFanOutBatchRunner for the
// action that a coordinator is evaluating.
func newRemoteFanOutBatchRunner(
	client remoteexecution.Client[*model_executewithstorage.NamespacedAction, *model_core.Decodable[object.LocalReference], *model_core.Decodable[object.LocalReference]],
	builderPublicKey *ecdh.PublicKey,
	action *model_executewithstorage.NamespacedAction,
	objectManager model_core.ObjectManager[buffered.Reference, buffered.ReferenceMetadata],
	objectExporter model_core.ObjectExporter[buffered.Reference, object.LocalReference],
	actionWriter model_core.MessageObjectWriter[buffered.ReferenceMetadata, model_evaluation_pb.ActionView],
	resultReader model_parser.MessageObjectReader[buffered.Reference, model_evaluation_pb.ResultView],
	coordinatorAction model_core.Message[model_evaluation_pb.ActionView, buffered.Reference],
) *RemoteFanOutBatchRunner {
	return &RemoteFanOutBatchRunner{
		client: model_executewithstorage.NewObjectExportingClient(
			model_executewithstorage.NewNamespaceAddingClient(client, action.Namespace),
			objectExporter,
		),
		builderPublicKey:  builderPublicKey,
		actionEncoders:    action.Encoders,
		objectManager:     objectManager,
		actionWriter:      actionWriter,
		resultReader:      resultReader,
		coordinatorAction: coordinatorAction,
	}
}
