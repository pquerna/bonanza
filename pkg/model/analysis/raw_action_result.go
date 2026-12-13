package analysis

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/status"
)

var commandActionObjectType = util.Must(protorecord.NewKey(model_command_pb.ActionView{}.Type()))

func (c *baseComputer[TReference, TMetadata]) ComputeRawActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.RawActionResult_KeyView, TReference], e RawActionResultEnvironment[TReference, TMetadata]) (PatchedRawActionResultValue[TMetadata], error) {
	actionEncodersValue := e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	if !actionEncodersValue.IsSet() || !gotActionEncoders {
		return PatchedRawActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Obtain the public key of the target platform, which is used
	// to route the request to the right worker and to encrypt the
	// action.
	executeRequest := model_core.Nested(key, key.Message.GetExecuteRequest())
	if !executeRequest.Message.IsSet() {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("no execute request specified")
	}
	platformECDHPublicKey, err := crypto.ParsePKIXECDHPublicKey(executeRequest.Message.GetPlatformPkixPublicKey())
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid platform PKIX public key: %w", err)
	}

	// Use the reference of the Command message as the stable
	// fingerprint of the action, which the scheduler can use to
	// keep track of performance characteristics. Compute a hash to
	// masquerade the actual Command reference.
	actionReference, err := model_core.FlattenDecodableReference(model_core.Nested(executeRequest, executeRequest.Message.GetActionReference()))
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid action reference: %w", err)
	}
	action, err := actionEncoders.Readers.CommandAction.ReadObject(ctx, actionReference)
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("failed to read action: %w", err)
	}
	commandReference, err := model_core.FlattenDecodableReference(model_core.Nested(action, action.Message.GetCommandReference()))
	if err != nil {
		return PatchedRawActionResultValue[TMetadata]{}, fmt.Errorf("invalid command reference: %w", err)
	}
	commandReferenceSHA256 := sha256.Sum256(commandReference.Value.GetRawReference())

	// If an action cache is used, store results without any fields
	// that differ between runs, so that results obtained from the
	// cache are identical to those of actions that are run.
	//
	// Only results of actions that succeeded (i.e., that have
	// status OK and exit code zero) are stored, which matches the
	// default behavior of Bazel's remote cache. Failures may be
	// transient (e.g., timeouts, or the worker failing to download
	// inputs), and non-zero exit codes are often caused by flaky
	// tests. Not storing these ensures that they are retried by
	// subsequent builds.
	//
	// Successful results are stored regardless of whether the
	// action depends on state of the worker that is not captured by
	// the action (e.g., repository_ctx.execute() and
	// repository_ctx.which(), or probes for paths on the host).
	// These results were already stored as part of the evaluation
	// cache through values of RawActionResult, under keys that also
	// only depend on the action. Failed probes (e.g., a tool that is
	// not installed yet) are no longer stored.
	executionClient := c.executionClient
	var outcomeOnlyResultReference *model_core.Decodable[TReference]
	if c.actionCache != nil {
		executionClient = model_executewithstorage.NewCachingClient(
			executionClient,
			c.actionCache,
			func(ctx context.Context, resultReference *model_core.Decodable[TReference]) (*model_core.Decodable[TReference], bool, error) {
				r, succeeded, err := storeOutcomeOnlyResult(ctx, actionEncoders, e, *resultReference)
				if err != nil {
					return nil, false, err
				}
				outcomeOnlyResultReference = &r
				return outcomeOnlyResultReference, succeeded, nil
			},
			util.DefaultErrorLogger,
		)
	}

	var resultReference *model_core.Decodable[TReference]
	var errExecution error
	for update := range executionClient.RunAction(
		ctx,
		platformECDHPublicKey,
		&model_executewithstorage.Action[TReference]{
			Reference: &actionReference,
			Encoders:  actionEncodersValue.Message.GetActionEncoders(),
			Type:      commandActionObjectType,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			StableFingerprint: commandReferenceSHA256[:],
			ExecutionTimeout:  executeRequest.Message.GetExecutionTimeout().ToProto(),
		}.Build(),
		&resultReference,
		&errExecution,
	) {
		stage := model_analysis_pb.RawActionResult_Progress_QUEUED
		if update.Stage == remoteexecution.ExecutionStageExecuting {
			stage = model_analysis_pb.RawActionResult_Progress_EXECUTING
		}
		e.ReportRawActionResultProgress((&model_analysis_pb.RawActionResult_ProgressBuilder{}).SetStage(stage))
	}
	if errExecution != nil {
		return PatchedRawActionResultValue[TMetadata]{}, errExecution
	}
	if resultReference == nil {
		return PatchedRawActionResultValue[TMetadata]{}, errors.New("worker did not return a result")
	}

	if outcomeOnlyResultReference == nil {
		// The result was obtained from the cache, or no cache
		// is used. Results in the cache are already stored
		// without any fields that differ between runs, in which
		// case this yields an identical object.
		r, _, err := storeOutcomeOnlyResult(ctx, actionEncoders, e, *resultReference)
		if err != nil {
			return PatchedRawActionResultValue[TMetadata]{}, err
		}
		outcomeOnlyResultReference = &r
	}

	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.RawActionResult_ValueBuilder {
		return (&model_analysis_pb.RawActionResult_ValueBuilder{}).SetResultReference(patcher.AddDecodableReference(
			model_core.CopyDecodable(
				*outcomeOnlyResultReference,
				model_core.CaptureExistingObject(e, outcomeOnlyResultReference.Value),
			),
		).Build())
	}), nil
}

// storeOutcomeOnlyResult reads a Result message returned by a worker,
// and stores a copy of it that only contains the fields that describe
// the outcome of the action. It returns a reference to the copy, and
// whether the action succeeded, meaning that it has status OK and exit
// code zero.
func storeOutcomeOnlyResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	actionEncoders *ActionEncoders[TReference, TMetadata],
	objectManager model_core.ObjectManager[TReference, TMetadata],
	resultReference model_core.Decodable[TReference],
) (model_core.Decodable[TReference], bool, error) {
	result, err := actionEncoders.Readers.CommandResult.ReadObject(ctx, resultReference)
	if err != nil {
		return model_core.Decodable[TReference]{}, false, fmt.Errorf("failed to read completion event: %w", err)
	}
	createdResult, err := actionEncoders.Writers.CommandResult.EncodeObject(model_core.BuildPatched(newOutcomeOnlyResult(objectManager, result)))
	if err != nil {
		return model_core.Decodable[TReference]{}, false, fmt.Errorf("failed to create result: %w", err)
	}
	capturedResult, err := createdResult.Value.Capture(ctx, objectManager)
	if err != nil {
		return model_core.Decodable[TReference]{}, false, fmt.Errorf("failed to capture result: %w", err)
	}
	succeeded := status.ErrorProto(result.Message.GetStatus().ToProto()) == nil && result.Message.GetExitCode() == 0
	return model_core.CopyDecodable(createdResult, objectManager.ReferenceObject(capturedResult)), succeeded, nil
}

// newOutcomeOnlyResult creates a copy of a Result message returned by a
// worker that only contains the fields that describe the outcome of the
// action: its status, exit code and outputs.
//
// Fields such as worker_id, auxiliary_metadata (e.g., resource usage)
// and log_timings differ between runs of the same action, even if the
// outputs are identical. As values of RawActionResult are embedded into
// the values and keys of everything that depends on them, storing them
// would cause dependents to be recomputed every time an action is run
// again, whether due to concurrent cache misses, eviction or duplicate
// execution. Clients that are interested in these fields can obtain
// them from the completion event of the execution.
func newOutcomeOnlyResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	capturer model_core.ExistingObjectCapturer[TReference, TMetadata],
	result model_core.Message[model_command_pb.ResultView, TReference],
) model_core.PatchedMessage[*model_command_pb.ResultBuilder, TMetadata] {
	return model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_command_pb.ResultBuilder {
		return (&model_command_pb.ResultBuilder{}).
			SetStatus(model_core.Patch(capturer, model_core.Nested(result, result.Message.GetStatus())).Merge(patcher)).
			SetExitCode(result.Message.GetExitCode()).
			SetOutputsReference(model_core.Patch(capturer, model_core.Nested(result, result.Message.GetOutputsReference())).Merge(patcher))
	})
}

// RawActionResultEnvironmentForTesting is used to generate mocks for
// unit testing ComputeRawActionResultValue().
type RawActionResultEnvironmentForTesting RawActionResultEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// convertDictToEnvironmentVariableList converts a map of environment
// variables to a B-tree that can be embedded into a Command.
func convertDictToEnvironmentVariableList[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	environment map[string]string,
	actionEncoder model_encoding.DeterministicBinaryEncoder,
	referenceFormat object.ReferenceFormat,
	capturer model_core.CreatedObjectCapturer[TMetadata],
) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	templates := make(map[string]protorecord.Built[model_command_pb.StringTemplateView], len(environment))
	for name, value := range environment {
		templates[name] = model_command.NewPlainStringTemplate(value)
	}
	return convertTemplateDictToEnvironmentVariableList(ctx, templates, actionEncoder, referenceFormat, capturer)
}

// convertTemplateDictToEnvironmentVariableList is identical to
// convertDictToEnvironmentVariableList, except that the values of the
// environment variables are StringTemplates.
func convertTemplateDictToEnvironmentVariableList[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	environment map[string]protorecord.Built[model_command_pb.StringTemplateView],
	actionEncoder model_encoding.DeterministicBinaryEncoder,
	referenceFormat object.ReferenceFormat,
	capturer model_core.CreatedObjectCapturer[TMetadata],
) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	environmentVariablesBuilder := btree.NewBuilder(
		ctx,
		newActionBTreeOptions(actionEncoder, referenceFormat, capturer),
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer environmentVariablesBuilder.Discard()
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		if err := environmentVariablesBuilder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(environment[name]).
					Build(),
			),
			name,
		); err != nil {
			return model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]{}, err
		}
	}
	envList, err := environmentVariablesBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]{}, err
	}
	return buildAllPatched(envList), nil
}

// newActionBTreeOptions returns the options that are needed to
// construct B-trees that are stored in commands of actions. These use
// fixed chunking parameters.
func newActionBTreeOptions[TMetadata model_core.ReferenceMetadata](actionEncoder model_encoding.DeterministicBinaryEncoder, referenceFormat object.ReferenceFormat, capturer model_core.CreatedObjectCapturer[TMetadata]) btree.Options[TMetadata] {
	return btree.Options[TMetadata]{
		Capturer:           capturer,
		Encoder:            actionEncoder,
		ChunkingParameters: newActionChunkingParameters(referenceFormat),
	}
}

// newActionChunkingParameters returns the chunking parameters of
// objects belonging to commands of actions.
func newActionChunkingParameters(referenceFormat object.ReferenceFormat) chunking.Parameters {
	return util.Must(chunking.NewParameters(1<<16, 8<<16, referenceFormat))
}

// newActionSpillOptions returns the options that are needed to
// construct messages containing Spillable fields that are stored in
// commands of actions.
func newActionSpillOptions[TMetadata model_core.ReferenceMetadata](actionEncoder model_encoding.DeterministicBinaryEncoder, referenceFormat object.ReferenceFormat, capturer model_core.CreatedObjectCapturer[TMetadata]) spill.Options[TMetadata] {
	return spill.Options[TMetadata]{
		Capturer:         capturer,
		Encoder:          actionEncoder,
		ReferenceFormat:  referenceFormat,
		MinimumSizeBytes: newActionChunkingParameters(referenceFormat).GetMinimumSizeBytes(),
	}
}

// newPlainArgumentList creates the root of a B-tree of type
// Command.ArgumentNode containing a small number of arguments, which
// are stored as leaves.
func newPlainArgumentList[TMetadata model_core.ReferenceMetadata](arguments ...string) model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.Command_ArgumentNodeView]], TMetadata] {
	elements := make([]protorecord.Built[model_command_pb.Command_ArgumentNodeView], 0, len(arguments))
	for _, argument := range arguments {
		elements = append(elements, newArgumentListLeaf(argument).Built)
	}
	return model_core.NewSimplePatchedMessage[TMetadata](protorecord.BuildRepeatedMessage(elements...))
}

// buildCommand builds a Command message, given a builder that has all
// fields set that are not spillable, other than the directory and file
// creation parameters. The arguments, environment variables and output
// path pattern are spilled into a separate object if the command is
// large. Ownership of the values is transferred to buildCommand().
func buildCommand[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	actionEncoder model_encoding.DeterministicBinaryEncoder,
	referenceFormat object.ReferenceFormat,
	capturer model_core.ObjectCapturer[TReference, TMetadata],
	command *model_command_pb.CommandBuilder,
	directoryCreationParameters model_core.Message[model_filesystem_pb.DirectoryCreationParametersView, TReference],
	fileCreationParameters model_core.Message[model_filesystem_pb.FileCreationParametersView, TReference],
	arguments model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.Command_ArgumentNodeView]], TMetadata],
	environmentVariables model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata],
	outputPathPattern model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata],
) (model_core.PatchedMessage[*model_command_pb.CommandBuilder, TMetadata], error) {
	patcher := model_core.NewReferencePatcher[TMetadata]()
	command.
		SetDirectoryCreationParameters(model_core.Patch(capturer, directoryCreationParameters).Merge(patcher)).
		SetFileCreationParameters(model_core.Patch(capturer, fileCreationParameters).Merge(patcher))
	return spill.Build(
		ctx,
		newActionSpillOptions(actionEncoder, referenceFormat, capturer),
		model_core.NewPatchedMessage(command, patcher),
		spill.NewListField((*model_command_pb.CommandBuilder).SetArguments, arguments),
		spill.NewListField((*model_command_pb.CommandBuilder).SetEnvironmentVariables, environmentVariables),
		spill.NewField((*model_command_pb.CommandBuilder).SetOutputPathPattern, outputPathPattern),
	)
}

type (
	// argumentListNode is a node of a B-tree of type
	// Command.ArgumentNode that is under construction.
	argumentListNode = btree.Node[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}]
	// environmentVariableListNode is a node of a B-tree of type
	// EnvironmentVariableList that is under construction.
	environmentVariableListNode = btree.Node[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string]
)

// buildAllPatched converts the nodes of the root of a B-tree to their
// built form, so that they can be provided to spill.NewListField().
// Ownership of the references is transferred to the returned message.
func buildAllPatched[
	TLeafView messagetype.TemplateArgument[TLeafView],
	TSummaryView messagetype.TemplateArgument[TSummaryView],
	TSummary any,
	TMetadata model_core.ReferenceMetadata,
](nodes model_core.PatchedMessage[[]btree.Node[TLeafView, TSummaryView, TSummary], TMetadata]) model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeafView, TSummaryView]]], TMetadata] {
	return model_core.NewPatchedMessage(btree.BuildAll(nodes.Message), nodes.Patcher)
}

// newArgumentListLeaf creates a leaf of a B-tree of type Command.ArgumentNode
// that is under construction.
func newArgumentListLeaf(argument string) argumentListNode {
	return btree.NewLeaf[model_command_pb.StringTemplateView, wellknown.EmptyView](model_command.NewPlainStringTemplate(argument), struct{}{})
}

func newArgumentsBuilder[TMetadata model_core.ReferenceMetadata](ctx context.Context, actionEncoder model_encoding.DeterministicBinaryEncoder, referenceFormat object.ReferenceFormat, objectCapturer model_core.CreatedObjectCapturer[TMetadata]) btree.Builder[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}, TMetadata] {
	return btree.NewBuilder(
		ctx,
		newActionBTreeOptions(actionEncoder, referenceFormat, objectCapturer),
		btree.Summarizer[model_command_pb.StringTemplateView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_command_pb.StringTemplateView]{}),
	)
}
