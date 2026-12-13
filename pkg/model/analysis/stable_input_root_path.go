package analysis

import (
	"context"
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func (c *baseComputer[TReference, TMetadata]) ComputeStableInputRootPathValue(ctx context.Context, key model_analysis_pb.StableInputRootPath_KeyView, e StableInputRootPathEnvironment[TReference, TMetadata]) (PatchedStableInputRootPathValue[TMetadata], error) {
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if repoPlatform.IsSet() && len(repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()) == 0 {
		// Unlike Bazel, in which a host is always present, repo
		// platforms don't need to have workers. As there is no
		// worker to ask, use a fixed path, so that results
		// don't depend on any worker.
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.StableInputRootPath_ValueBuilder{}).
				SetInputRootPath(repoPlatformWithoutWorkersInputRootPath),
		), nil
	}

	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	directoryCreationParametersValue := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	repoEnvironmentVariables := e.GetRepoEnvironmentVariablesValue((&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName(key.GetRepoPlatformName()))
	if !gotActionEncoders ||
		!directoryCreationParametersValue.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersValue.IsSet() ||
		!gotFileReader ||
		!repoEnvironmentVariables.IsSet() ||
		!repoPlatform.IsSet() {
		return PatchedStableInputRootPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	execPKIXPublicKey := repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()

	// Construct a command that simply invokes "pwd" inside of the
	// stable input root path.
	referenceFormat := c.referenceFormat
	environmentVariableList := model_core.Patch(e, model_core.Nested(repoEnvironmentVariables, repoEnvironmentVariables.Message.GetEnvironmentVariables()))

	command, err := buildCommand(
		ctx,
		actionEncoders.Encoder,
		referenceFormat,
		e,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(path.EmptyBuilder.GetUNIXString()).
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID),
		model_core.Nested(directoryCreationParametersValue, directoryCreationParametersValue.Message.GetDirectoryCreationParameters()),
		model_core.Nested(fileCreationParametersValue, fileCreationParametersValue.Message.GetFileCreationParameters()),
		newPlainArgumentList[TMetadata]("pwd"),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, err
	}
	createdCommand, err := actionEncoders.Writers.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(ctx, e)
		if err != nil {
			return nil, err
		}
		// The input root is empty, meaning it is not
		// backed by an object.
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).
				SetMaximumSymlinkEscapementLevels(0).Build()), nil
	})
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := actionEncoders.Writers.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	// Invoke "pwd".
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.SuccessfulActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdAction, e)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(60).Build()).Build()), nil
	})
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to create action result key: %w", err)
	}
	actionResult := e.GetSuccessfulActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return PatchedStableInputRootPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Capture the standard output of "pwd" and trim the trailing
	// newline character that it adds.
	outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	stdout, err := model_command.ReadLogByName(ctx, fileReader, outputs, model_command.StdoutLogName, 1<<20)
	if err != nil {
		return PatchedStableInputRootPathValue[TMetadata]{}, fmt.Errorf("failed to read standard output: %w", err)
	}

	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.StableInputRootPath_ValueBuilder{}).
			SetInputRootPath(strings.TrimSuffix(string(stdout), "\n")),
	), nil
}

// repoPlatformWithoutWorkersInputRootPath is the path at which module
// extensions and repository rules observe the input root if they are
// evaluated on a repo platform that has no workers.
const repoPlatformWithoutWorkersInputRootPath = "/input_root"

// StableInputRootPathEnvironmentForTesting is used to generate mocks
// for testing ComputeStableInputRootPathValue().
type StableInputRootPathEnvironmentForTesting StableInputRootPathEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

func (baseComputer[TReference, TMetadata]) ComputeStableInputRootPathObject(stableInputRootPath model_core.Message[model_analysis_pb.StableInputRootPath_ValueView, TReference]) (*model_starlark.BarePath, error) {
	// TODO: This currently assumes UNIX-based paths. We should
	// likely add an option on the platform that controls the
	// pathname format.
	var resolver model_starlark.PathResolver
	if err := path.Resolve(path.UNIXFormat.NewParser(stableInputRootPath.Message.GetInputRootPath()), &resolver); err != nil {
		return nil, fmt.Errorf("failed to resolve stable input root path: %w", err)
	}
	return resolver.CurrentPath, nil
}
