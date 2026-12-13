package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformOperatingSystemValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyView, e RegisteredRepoPlatformOperatingSystemEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformOperatingSystemValue[TMetadata], error) {
	repoPlatformValue := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !repoPlatformValue.IsSet() {
		return PatchedRegisteredRepoPlatformOperatingSystemValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	operatingSystem := repoPlatformValue.Message.GetRepoPlatform().GetOperatingSystem()
	if !operatingSystem.IsSet() {
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}), nil
	}
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch(operatingSystem.GetArch()).
					SetName(operatingSystem.GetName()).
					Build(),
			),
	), nil
}

// RegisteredRepoPlatformOperatingSystemEnvironmentForTesting is used
// to generate mocks for testing
// ComputeRegisteredRepoPlatformOperatingSystemValue().
type RegisteredRepoPlatformOperatingSystemEnvironmentForTesting RegisteredRepoPlatformOperatingSystemEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
