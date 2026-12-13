package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRegisteredToolchainsForType(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newToolchain := func(toolchain string) *model_analysis_pb.RegisteredToolchainNodeBuilder {
		return (&model_analysis_pb.RegisteredToolchainNodeBuilder{}).
			SetLeaf((&model_analysis_pb.RegisteredToolchainBuilder{}).
				SetToolchain(toolchain).Build())
	}
	newToolchainType := func(toolchainType string, toolchains ...*model_analysis_pb.RegisteredToolchainNodeBuilder) *model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder {
		return (&model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder{}).
			SetLeaf((&model_analysis_pb.RegisteredToolchains_Value_RegisteredToolchainTypeBuilder{}).
				SetToolchainType(toolchainType).
				SetToolchains(protorecord.BuildAll(toolchains)).Build())
	}

	// Toolchains of type @@b+//:type are stored in a separate
	// object, so that they span multiple objects.
	bToolchainsObject := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.RegisteredToolchainNodeView]] {
		return (&list_pb.ListBuilder[model_analysis_pb.RegisteredToolchainNodeView]{}).SetElements(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainNodeBuilder{
			newToolchain("@@b+//:toolchain2"),
			newToolchain("@@b+//:toolchain1"),
		})).Build()
	})
	newBToolchains := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.RegisteredToolchainNodeBuilder {
		return []*model_analysis_pb.RegisteredToolchainNodeBuilder{
			(&model_analysis_pb.RegisteredToolchainNodeBuilder{}).
				SetParent((&model_analysis_pb.RegisteredToolchainNode_ParentBuilder{}).
					SetReference(attachObject(patcher, bToolchainsObject).Build()).Build()),
			newToolchain("@@b+//:toolchain3"),
		}
	}

	// Toolchain types are stored in a B-tree that spans multiple
	// objects as well.
	newToolchainTypesObject := func(toolchainTypes func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
		return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeView]] {
			return (&list_pb.ListBuilder[model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeView]{}).SetElements(protorecord.BuildAll(toolchainTypes(patcher))).Build()
		})
	}
	toolchainTypesObject1 := newToolchainTypesObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder {
		return []*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder{
			newToolchainType("@@a+//:type", newToolchain("@@a+//:toolchain")),
			newToolchainType("@@b+//:type", newBToolchains(patcher)...),
		}
	})
	toolchainTypesObject2 := newToolchainTypesObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder {
		return []*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder{
			newToolchainType("@@d+//:type", newToolchain("@@d+//:toolchain2"), newToolchain("@@d+//:toolchain1")),
			newToolchainType("@@e+//:type", newToolchain("@@e+//:toolchain")),
		}
	})
	newParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], createdObject model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]], firstToolchainType string) *model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder {
		return (&model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder{}).
			SetParent((&model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNode_ParentBuilder{}).
				SetReference(attachObject(patcher, createdObject).Build()).
				SetSummary((&model_analysis_pb.RegisteredToolchainTypeListSummaryBuilder{}).
					SetFirstToolchainType(firstToolchainType).Build()).Build())
	}
	registeredToolchainsValue := newBuilderView[model_analysis_pb.RegisteredToolchains_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchains_ValueBuilder {
		return (&model_analysis_pb.RegisteredToolchains_ValueBuilder{}).
			SetToolchainTypes(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchains_Value_ToolchainTypeNodeBuilder{
				newParent(patcher, toolchainTypesObject1, "@@a+//:type"),
				newParent(patcher, toolchainTypesObject2, "@@d+//:type"),
			}))
	})

	newEnvironment := func() *MockRegisteredToolchainsForTypeEnvironmentForTesting {
		e := NewMockRegisteredToolchainsForTypeEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetRegisteredToolchainsValue(
			eqKey(&model_analysis_pb.RegisteredToolchains_KeyBuilder{}),
		).Return(registeredToolchainsValue)
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(func(reference model_core.CreatedObjectTree) model_core.CreatedObjectTree {
				return reference
			}).
			AnyTimes()
		return e
	}
	compute := func(e *MockRegisteredToolchainsForTypeEnvironmentForTesting, toolchainType string) (model_core.PatchedMessage[*model_analysis_pb.RegisteredToolchainsForType_ValueBuilder, model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredToolchainsForTypeValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredToolchainsForType_KeyView]((&model_analysis_pb.RegisteredToolchainsForType_KeyBuilder{}).
				SetToolchainType(toolchainType)),
			e,
		)
	}

	t.Run("MissingRegisteredToolchains", func(t *testing.T) {
		e := NewMockRegisteredToolchainsForTypeEnvironmentForTesting(ctrl)
		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetRegisteredToolchainsValue(
			eqKey(&model_analysis_pb.RegisteredToolchains_KeyBuilder{}),
		).Return(model_core.Message[model_analysis_pb.RegisteredToolchains_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, "@@a+//:type")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("NestedToolchains", func(t *testing.T) {
		// The toolchains of a type should be returned as is,
		// including the parts that are stored in other objects,
		// so that the order of registration is preserved.
		value, err := compute(newEnvironment(), "@@b+//:type")
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchainsForType_ValueBuilder {
			return (&model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}).
				SetToolchains(protorecord.BuildAll(newBToolchains(patcher)))
		}, value)
	})

	t.Run("InlineToolchains", func(t *testing.T) {
		value, err := compute(newEnvironment(), "@@d+//:type")
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchainsForType_ValueBuilder {
			return (&model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}).
				SetToolchains(protorecord.BuildAll([]*model_analysis_pb.RegisteredToolchainNodeBuilder{
					newToolchain("@@d+//:toolchain2"),
					newToolchain("@@d+//:toolchain1"),
				}))
		}, value)
	})

	for name, toolchainType := range map[string]string{
		"Before":  "@@0+//:type",
		"Between": "@@c+//:type",
		"After":   "@@f+//:type",
	} {
		t.Run("NoToolchains"+name, func(t *testing.T) {
			// Toolchain types for which no toolchains are
			// registered should yield an empty list,
			// regardless of whether the type sorts before,
			// in between or after the ones that are
			// registered.
			value, err := compute(newEnvironment(), toolchainType)
			require.NoError(t, err)
			requireEqualPatchedBuilders(t, func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredToolchainsForType_ValueBuilder {
				return &model_analysis_pb.RegisteredToolchainsForType_ValueBuilder{}
			}, value)
		})
	}
}
