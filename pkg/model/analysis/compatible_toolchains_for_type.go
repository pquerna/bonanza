package analysis

import (
	"context"
	"fmt"
	"slices"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
)

var commandLineOptionPlatformsLabel = util.Must(label.NewCanonicalLabel("@@bazel_tools+//command_line_option:platforms"))

type getTargetPlatformInfoProviderEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ExistingObjectCapturer[TReference, TMetadata]
	getProviderFromVisibleConfiguredTargetEnvironment[TReference, TMetadata]
}

func getTargetPlatformInfoProvider[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	e getTargetPlatformInfoProviderEnvironment[TReference, TMetadata],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) (model_core.Message[model_starlark_pb.Struct_FieldsView, TReference], error) {
	platformsLabelStr := commandLineOptionPlatformsLabel.String()
	platformInfoProvider, _, err := getProviderFromVisibleConfiguredTarget(
		e,
		commandLineOptionPlatformsLabel.GetCanonicalPackage().String(),
		platformsLabelStr,
		configurationReference,
		platformInfoProviderIdentifier,
	)
	if err != nil {
		return model_core.Message[model_starlark_pb.Struct_FieldsView, TReference]{}, fmt.Errorf("failed to obtain PlatformInfo provider for target %#v: %w", platformsLabelStr, err)
	}
	return platformInfoProvider, nil
}

// getTargetPlatformConstraints returns the constraints of the target
// platform of a configuration, sorted by setting.
func getTargetPlatformConstraints[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e getTargetPlatformInfoProviderEnvironment[TReference, TMetadata],
	valueReaders *model_starlark.ValueReaders[TReference],
	configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference],
) ([]*model_analysis_pb.ConstraintBuilder, error) {
	platformInfoProvider, err := getTargetPlatformInfoProvider(e, configurationReference)
	if err != nil {
		return nil, err
	}
	constraintsValue, err := model_starlark.GetStructFieldValue(ctx, valueReaders.ListView, platformInfoProvider, "constraints")
	if err != nil {
		return nil, fmt.Errorf("failed to obtain constraints field of PlatformInfo provider of target platform: %w", err)
	}
	constraints, err := extractFromPlatformInfoConstraints(ctx, valueReaders, constraintsValue)
	if err != nil {
		return nil, fmt.Errorf("failed to extract constraints from PlatformInfo provider of target platform: %w", err)
	}
	return constraints, nil
}

func (*baseComputer[TReference, TMetadata]) ComputeCompatibleToolchainsForTypeValue(ctx context.Context, key model_core.Message[model_analysis_pb.CompatibleToolchainsForType_KeyView, TReference], e CompatibleToolchainsForTypeEnvironment[TReference, TMetadata]) (PatchedCompatibleToolchainsForTypeValue[TMetadata], error) {
	analysisReaders, gotAnalysisReaders := getAnalysisReaders(e)
	valueReaders, gotValueReaders := getStarlarkValueReaders(e)

	registeredToolchains := e.GetRegisteredToolchainsForTypeValue((&model_analysis_pb.RegisteredToolchainsForType_KeyBuilder{}).
		SetToolchainType(key.Message.GetToolchainType()))
	if !registeredToolchains.IsSet() || !gotAnalysisReaders || !gotValueReaders {
		return PatchedCompatibleToolchainsForTypeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	configurationReference := model_core.Nested(key, key.Message.GetConfigurationReference())
	constraints, err := getTargetPlatformConstraints(ctx, e, valueReaders, configurationReference)
	if err != nil {
		return PatchedCompatibleToolchainsForTypeValue[TMetadata]{}, err
	}

	missingDependencies := false
	patcher := model_core.NewReferencePatcher[TMetadata]()
	var compatibleToolchains []protorecord.Built[model_analysis_pb.RegisteredToolchainView]
	var errIter error
FindCompatibleToolchains:
	for toolchain := range btree.AllLeaves(
		ctx,
		analysisReaders.RegisteredToolchain,
		model_core.Nested(registeredToolchains, registeredToolchains.Message.GetToolchains()),
		&errIter,
	) {
		if compatibleWith := toolchain.Message.GetCompatibleWith(); compatibleWith.IsSet() && !constraintsAreCompatible(slices.Values(constraints), compatibleWith.GetTarget().Values()) {
			// Missing incompatible constraint value.
			continue FindCompatibleToolchains
		}

		for targetSetting := range toolchain.Message.GetTargetSettings().Values() {
			targetSettingLabel, err := label.NewCanonicalLabel(targetSetting)
			if err != nil {
				return PatchedCompatibleToolchainsForTypeValue[TMetadata]{}, fmt.Errorf("invalid target setting label %#v: %w", targetSettingLabel, err)
			}
			selectValue := e.GetSelectValue(
				model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.Select_KeyBuilder {
					return (&model_analysis_pb.Select_KeyBuilder{}).
						SetConditionIdentifiers(protorecord.BuildRepeatedString(targetSetting)).
						SetConfigurationReference(model_core.Patch(e, configurationReference).Merge(patcher)).
						// Visibility for target settings is already
						// validated when configuring the toolchain target.
						SetFromPackage(targetSettingLabel.GetCanonicalPackage().String())
				}),
			)
			if !selectValue.IsSet() {
				missingDependencies = true
				continue
			}
			if selectValue.Message.GetConditionIndices().IsEmpty() {
				// Incompatible target setting.
				continue FindCompatibleToolchains
			}
		}
		compatibleToolchains = append(compatibleToolchains, model_core.Patch(e, toolchain).Merge(patcher))
	}
	if errIter != nil {
		return PatchedCompatibleToolchainsForTypeValue[TMetadata]{}, errIter
	}
	if missingDependencies {
		return PatchedCompatibleToolchainsForTypeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	return model_core.NewPatchedMessage(
		(&model_analysis_pb.CompatibleToolchainsForType_ValueBuilder{}).
			SetToolchains(protorecord.BuildRepeatedMessage(compatibleToolchains...)),
		patcher,
	), nil
}

// CompatibleToolchainsForTypeEnvironmentForTesting is used to generate
// mocks for testing ComputeCompatibleToolchainsForTypeValue().
type CompatibleToolchainsForTypeEnvironmentForTesting CompatibleToolchainsForTypeEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
