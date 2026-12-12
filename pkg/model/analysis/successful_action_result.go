package analysis

import (
	"context"
	"fmt"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeSuccessfulActionResultValue(ctx context.Context, key model_core.Message[model_analysis_pb.SuccessfulActionResult_KeyView, TReference], e SuccessfulActionResultEnvironment[TReference, TMetadata]) (PatchedSuccessfulActionResultValue[TMetadata], error) {
	patchedExecuteRequest := model_core.Patch(e, model_core.Nested(key, key.Message.GetExecuteRequest()))
	actionResult := e.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(patchedExecuteRequest.Message),
			patchedExecuteRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return PatchedSuccessfulActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	if exitCode := actionResult.Message.GetExitCode(); exitCode != 0 {
		directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
		fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
		if !gotDirectoryReaders || !gotFileReader {
			return PatchedSuccessfulActionResultValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
		if err == nil {
			stderr, err := model_command.MaybeReadLogByName(ctx, fileReader, outputs, model_command.StderrLogName, 1<<20)
			if err == nil && len(stderr) > 0 {
				return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d: %s", exitCode, stderr)
			}
		}
		return PatchedSuccessfulActionResultValue[TMetadata]{}, fmt.Errorf("action completed with non-zero exit code %d", exitCode)
	}

	patchedOutputsReference := model_core.Patch(e, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.SuccessfulActionResult_ValueBuilder{}).SetOutputsReference(patchedOutputsReference.Message),
		patchedOutputsReference.Patcher,
	), nil
}
