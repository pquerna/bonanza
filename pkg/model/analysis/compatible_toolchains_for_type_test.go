package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestCompatibleToolchainsForType(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const toolchainType = "@@rules+//toolchains:type"
	newToolchain := func(toolchain, targetOS string) *model_analysis_pb.RegisteredToolchainBuilder {
		registeredToolchain := (&model_analysis_pb.RegisteredToolchainBuilder{}).
			SetToolchain(toolchain)
		if targetOS != "" {
			registeredToolchain.SetCompatibleWith((&model_analysis_pb.RegisteredToolchain_CompatibleWithBuilder{}).
				SetTarget(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
					SetSetting("@@platforms//os:os").
					SetValue(targetOS).Build())).Build())
		}
		return registeredToolchain
	}
	newLeaf := func(toolchain *model_analysis_pb.RegisteredToolchainBuilder) *model_analysis_pb.RegisteredToolchainNodeBuilder {
		return (&model_analysis_pb.RegisteredToolchainNodeBuilder{}).SetLeaf(toolchain.Build())
	}

	t.Run("MultipleObjects", func(t *testing.T) {
		// Toolchains registered for a type may be stored in a
		// B-tree spanning multiple objects. Compatible
		// toolchains should be returned in the order in which
		// they were registered.
		e := NewMockCompatibleToolchainsForTypeEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()

		toolchainsObject := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]] {
			return (&list_pb.ListBuilder[model_analysis_pb.RegisteredToolchainNodeView]{}).SetElements(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainNodeBuilder{
				newLeaf(newToolchain("@@rules+//toolchains:windows", "@@platforms//os:windows")),
				newLeaf(newToolchain("@@rules+//toolchains:linux2", "@@platforms//os:linux")),
				newLeaf(newToolchain("@@rules+//toolchains:any", "")),
			})).Build()
		})
		e.EXPECT().GetRegisteredToolchainsForTypeValue(
			eqKey((&model_analysis_pb.RegisteredToolchainsForType_KeyBuilder{}).SetToolchainType(toolchainType)),
		).Return(newBuilderView[model_analysis_pb.RegisteredToolchainsForType_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchainsForType_ValueBuilder {
			return (&model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}).
				SetToolchains(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainNodeBuilder{
					newLeaf(newToolchain("@@rules+//toolchains:linux1", "@@platforms//os:linux")),
					(&model_analysis_pb.RegisteredToolchainNodeBuilder{}).
						SetParent((&model_analysis_pb.RegisteredToolchainNode_ParentBuilder{}).
							SetReference(attachObject(patcher, toolchainsObject).Build()).Build()),
					newLeaf(newToolchain("@@rules+//toolchains:linux3", "@@platforms//os:linux")),
				}))
		}))

		// The target platform is a Linux platform.
		e.EXPECT().GetVisibleTargetValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.VisibleTarget_KeyBuilder {
				return (&model_analysis_pb.VisibleTarget_KeyBuilder{}).
					SetFromPackage("@@bazel_tools+//command_line_option").
					SetToLabel("@@bazel_tools+//command_line_option:platforms")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.VisibleTarget_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.VisibleTarget_ValueBuilder{}).
			SetLabel("@@platforms//host"))))
		e.EXPECT().GetTargetProviderValue(
			eqPatchedBuilder(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.TargetProvider_KeyBuilder {
				return (&model_analysis_pb.TargetProvider_KeyBuilder{}).
					SetLabel("@@platforms//host").
					SetProviderIdentifier("@@builtins_core+//:exports.bzl%PlatformInfo")
			}),
		).Return(testMessageBuilderView[model_analysis_pb.TargetProvider_ValueView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.TargetProvider_ValueBuilder{}).
			SetFields((&model_starlark_pb.Struct_FieldsBuilder{}).
				SetKeys(protorecord.BuildRepeatedString("constraints")).
				SetValues(protorecord.BuildRepeatedMessage((&model_starlark_pb.ValueListBuilder{}).
					SetLeaf((&model_starlark_pb.ValueBuilder{}).
						SetDict((&model_starlark_pb.DictBuilder{}).
							SetEntries(protorecord.BuildRepeatedMessage((&model_starlark_pb.Dict_EntryNodeBuilder{}).
								SetLeaf((&model_starlark_pb.Dict_EntryBuilder{}).
									SetKey((&model_starlark_pb.ValueBuilder{}).SetLabel("@@platforms//os:os").Build()).
									SetValue((&model_starlark_pb.ValueBuilder{}).SetLabel("@@platforms//os:linux").Build()).Build()).Build())).Build()).Build()).Build())).Build()))))

		value, err := bct.computer.ComputeCompatibleToolchainsForTypeValue(
			ctx,
			testMessageBuilderView[model_analysis_pb.CompatibleToolchainsForType_KeyView](model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.CompatibleToolchainsForType_KeyBuilder{}).
				SetToolchainType(toolchainType))),
			e,
		)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.CompatibleToolchainsForType_ValueBuilder {
			return setTestMessages(&model_analysis_pb.CompatibleToolchainsForType_ValueBuilder{}, []*model_analysis_pb.RegisteredToolchainBuilder{
				newToolchain("@@rules+//toolchains:linux1", "@@platforms//os:linux"),
				newToolchain("@@rules+//toolchains:linux2", "@@platforms//os:linux"),
				newToolchain("@@rules+//toolchains:any", ""),
				newToolchain("@@rules+//toolchains:linux3", "@@platforms//os:linux"),
			}, (*model_analysis_pb.CompatibleToolchainsForType_ValueBuilder).SetToolchains)
		}, value)
	})
}
