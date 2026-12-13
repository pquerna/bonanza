package analysis

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	"bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// createdBTreeLeaf is a leaf of a B-tree that is returned by
// getCreatedBTreeLeaves(), together with the metadata of the object
// containing it.
type createdBTreeLeaf[TLeaf any] struct {
	leaf     TLeaf
	metadata []model_core.CreatedObjectTree
}

// getCreatedBTreeLeaves returns all leaves of a B-tree whose objects
// are captured as CreatedObjectTree, and the number of parent nodes.
// For each parent node, checkParent is called with its summary and the
// first leaf contained in it.
func getCreatedBTreeLeaves[TLeaf messagetype.TemplateArgument[TLeaf], TSummary messagetype.TemplateArgument[TSummary]](
	t *testing.T,
	nodes protorecord.RepeatedMessage[model_core_btree_pb.NodeView[TLeaf, TSummary]],
	metadata []model_core.CreatedObjectTree,
	checkParent func(summary TSummary, firstLeaf TLeaf),
) ([]createdBTreeLeaf[TLeaf], int) {
	var leaves []createdBTreeLeaf[TLeaf]
	parents := 0
	for node := range nodes.Values() {
		switch node.WhichLevel() {
		case model_core_btree_pb.Node_Leaf_case:
			leaves = append(leaves, createdBTreeLeaf[TLeaf]{
				leaf:     node.GetLeaf(),
				metadata: metadata,
			})
		case model_core_btree_pb.Node_Parent_case:
			parent := node.GetParent()
			reference, ok := parent.GetReference().GetReference()
			require.True(t, ok)
			child := metadata[reference]
			children, err := model_core.NewViewUnmarshaler[list_pb.ListView[model_core_btree_pb.NodeView[TLeaf, TSummary]]]().Unmarshal(child.Contents.GetPayload(), child.Contents.GetDegree())
			require.NoError(t, err)
			childLeaves, childParents := getCreatedBTreeLeaves(t, children.GetElements(), child.Metadata, checkParent)
			require.NotEmpty(t, childLeaves)
			checkParent(parent.GetSummary(), childLeaves[0].leaf)
			leaves = append(leaves, childLeaves...)
			parents += 1 + childParents
		default:
			t.Fatal("Unexpected node level")
		}
	}
	return leaves, parents
}

func TestEncodeRegisteredToolchains(t *testing.T) {
	ctx := context.Background()
	c := &baseComputer[object.LocalReference, model_core.CreatedObjectTree]{
		referenceFormat:    object.SHA256V1ReferenceFormat,
		chunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
	}
	analysisEncoders := &Encoders[object.LocalReference, model_core.CreatedObjectTree]{
		Encoder: model_encoding.NewChainedDeterministicBinaryEncoder(nil),
	}
	capturer := model_core.CreatedObjectCapturerFunc[model_core.CreatedObjectTree](
		func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
			return model_core.CreatedObjectTree(createdObject), nil
		},
	)

	t.Run("NoToolchains", func(t *testing.T) {
		value, err := c.encodeRegisteredToolchains(ctx, capturer, analysisEncoders, map[string][]*model_analysis_pb.RegisteredToolchainBuilder{})
		require.NoError(t, err)
		requireEqualBuilders(t, &model_analysis_pb.RegisteredToolchains_ValueBuilder{}, value.Message)
	})

	t.Run("Large", func(t *testing.T) {
		// Similar to rules_go, register a toolchain for many
		// combinations of execution and target platforms, so
		// that the toolchains of a single type need to be
		// stored in a B-tree spanning multiple objects. Also
		// register toolchains for enough other types that the
		// list of toolchain types spans multiple objects as
		// well.
		newToolchain := func(toolchain, execOS, targetOS string) *model_analysis_pb.RegisteredToolchainBuilder {
			return (&model_analysis_pb.RegisteredToolchainBuilder{}).
				SetCompatibleWith((&model_analysis_pb.RegisteredToolchain_CompatibleWithBuilder{}).
					SetExec(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
						SetSetting("@@platforms//os:os").
						SetValue(execOS).Build())).
					SetTarget(protorecord.BuildRepeatedMessage((&model_analysis_pb.ConstraintBuilder{}).
						SetSetting("@@platforms//os:os").
						SetValue(targetOS).Build())).Build()).
				SetToolchain(toolchain)
		}
		registeredToolchainsByType := map[string][]*model_analysis_pb.RegisteredToolchainBuilder{}
		const goToolchainType = "@@rules_go+//go:toolchain"
		for i := range 1000 {
			// Register toolchains in reverse alphabetical
			// order, as the order of registration needs to
			// be preserved.
			registeredToolchainsByType[goToolchainType] = append(
				registeredToolchainsByType[goToolchainType],
				newToolchain(
					fmt.Sprintf("@@rules_go++go_sdk+go_sdk_%04d//:toolchain", 999-i),
					fmt.Sprintf("@@platforms//os:exec%d", i%6),
					fmt.Sprintf("@@platforms//os:target%d", i%59),
				),
			)
		}
		for i := range 100 {
			toolchainType := fmt.Sprintf("@@rules_%03d+//toolchain:type", i)
			for j := range 1 + i%3 {
				registeredToolchainsByType[toolchainType] = append(
					registeredToolchainsByType[toolchainType],
					newToolchain(
						fmt.Sprintf("@@rules_%03d+//toolchain:toolchain%d", i, 2-j),
						"@@platforms//os:linux",
						"@@platforms//os:linux",
					),
				)
			}
		}
		toolchainsSizeBytes := 0
		for _, toolchains := range registeredToolchainsByType {
			for _, toolchain := range toolchains {
				toolchainsSizeBytes += len(util.Must(protorecord.Marshal(toolchain.Build())))
			}
		}

		value, err := c.encodeRegisteredToolchains(ctx, capturer, analysisEncoders, registeredToolchainsByType)
		require.NoError(t, err)

		// Even though the toolchains are far larger than the
		// maximum object size, the value itself must remain
		// small, so that it can be stored in a single object.
		_, metadata := value.Patcher.SortAndSetReferences()
		message := builderToView[model_analysis_pb.RegisteredToolchains_ValueView](value.Message)
		require.Greater(t, toolchainsSizeBytes, 10*c.chunkingParameters.GetMaximumSizeBytes())
		require.Less(t, len(message.Raw()), c.chunkingParameters.GetMaximumSizeBytes())

		// Toolchain types should be sorted by label, while
		// parent nodes hold the label of the first toolchain
		// type contained in them.
		toolchainTypes, toolchainTypeParents := getCreatedBTreeLeaves(
			t,
			message.GetToolchainTypes(),
			metadata,
			func(summary model_analysis_pb.RegisteredToolchainTypeListSummaryView, firstLeaf model_analysis_pb.RegisteredToolchains_Value_RegisteredToolchainTypeView) {
				require.Equal(t, firstLeaf.GetToolchainType(), summary.GetFirstToolchainType())
			},
		)
		require.Greater(t, toolchainTypeParents, 1)
		require.Len(t, toolchainTypes, len(registeredToolchainsByType))
		for i := 1; i < len(toolchainTypes); i++ {
			require.Less(t, toolchainTypes[i-1].leaf.GetToolchainType(), toolchainTypes[i].leaf.GetToolchainType())
		}

		// Toolchains of each type should be stored in the order
		// in which they were registered.
		for _, toolchainType := range toolchainTypes {
			expectedToolchains := registeredToolchainsByType[toolchainType.leaf.GetToolchainType()]
			toolchains, toolchainParents := getCreatedBTreeLeaves(
				t,
				toolchainType.leaf.GetToolchains(),
				toolchainType.metadata,
				func(wellknown.EmptyView, model_analysis_pb.RegisteredToolchainView) {},
			)
			if toolchainType.leaf.GetToolchainType() == goToolchainType {
				require.Greater(t, toolchainParents, 1)
			}
			require.Len(t, toolchains, len(expectedToolchains))
			for i, toolchain := range toolchains {
				require.Equal(t, util.Must(protorecord.Marshal(expectedToolchains[i].Build())), toolchain.leaf.Raw(), "Toolchain %d of type %#v", i, toolchainType.leaf.GetToolchainType())
			}
		}
	})
}

func TestMergeConstraints(t *testing.T) {
	newConstraints := func(settingsAndValues ...string) []*model_analysis_pb.ConstraintBuilder {
		var constraints []*model_analysis_pb.ConstraintBuilder
		for c := range slices.Chunk(settingsAndValues, 2) {
			constraints = append(constraints, (&model_analysis_pb.ConstraintBuilder{}).SetSetting(c[0]).SetValue(c[1]))
		}
		return constraints
	}
	requireMerged := func(t *testing.T, expected, a, b []*model_analysis_pb.ConstraintBuilder) {
		merged, ok := mergeConstraints(slices.Values(a), slices.Values(b))
		require.True(t, ok)
		require.Equal(t, len(expected), len(merged))
		for i := range expected {
			require.Equal(t, expected[i].GetSetting(), merged[i].GetSetting())
			require.Equal(t, expected[i].GetValue(), merged[i].GetValue())
		}
	}

	t.Run("Disjoint", func(t *testing.T) {
		// Registering a toolchain() through an alias
		// requires the target platform to satisfy the
		// constraints of both, sorted by setting.
		requireMerged(
			t,
			newConstraints("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64", "@@platforms//os:os", "@@platforms//os:linux"),
			newConstraints("@@platforms//os:os", "@@platforms//os:linux"),
			newConstraints("@@platforms//cpu:cpu", "@@platforms//cpu:x86_64"),
		)
	})

	t.Run("Overlapping", func(t *testing.T) {
		// Constraints that are required by both should only
		// be reported once, including ones that require the
		// default value.
		requireMerged(
			t,
			newConstraints("@@platforms//cpu:cpu", "", "@@platforms//os:os", "@@platforms//os:linux"),
			newConstraints("@@platforms//cpu:cpu", "", "@@platforms//os:os", "@@platforms//os:linux"),
			newConstraints("@@platforms//cpu:cpu", "", "@@platforms//os:os", "@@platforms//os:linux"),
		)
	})

	t.Run("Conflicting", func(t *testing.T) {
		// No platform can satisfy constraints requiring
		// different values for the same setting.
		_, ok := mergeConstraints(
			slices.Values(newConstraints("@@platforms//os:os", "@@platforms//os:linux")),
			slices.Values(newConstraints("@@platforms//os:os", "")),
		)
		require.False(t, ok)
	})
}
