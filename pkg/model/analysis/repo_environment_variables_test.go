package analysis_test

import (
	"context"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoEnvironmentVariables(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// variables are name-value pairs, sorted by name.
	type variables [][2]string
	newEnvironmentVariableList := func(vs variables) protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]] {
		leaves := make([]protorecord.Built[model_command_pb.EnvironmentVariableListView], 0, len(vs))
		for _, v := range vs {
			leaves = append(leaves, (&model_command_pb.EnvironmentVariableListBuilder{}).
				SetLeaf((&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(v[0]).
					SetValue(model_command.NewPlainStringTemplate(v[1])).
					Build()).
				Build())
		}
		return protorecord.BuildRepeatedMessage(leaves...)
	}
	// compute computes the environment variables of repo platform
	// "macos", given the ones provided through --repo_env and the
	// ones of the repo platform.
	compute := func(common, platform variables) (model_analysis.PatchedRepoEnvironmentVariablesValue[model_core.CreatedObjectTree], error) {
		e := NewMockRepoEnvironmentVariablesEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).Return(bct.newActionEncoders(), true)
		e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{})).
			Return(newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
				return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoEnvironmentVariables(newEnvironmentVariableList(common))
			}))
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("macos"))).
			Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
				return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					(&model_analysis_pb.RepoPlatformBuilder{}).
						SetName("macos").
						SetEnvironmentVariables(newEnvironmentVariableList(platform)).
						Build(),
				)
			}))
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, createdObject model_core.CreatedObject[model_core.CreatedObjectTree]) (model_core.CreatedObjectTree, error) {
				return model_core.CreatedObjectTree(createdObject), nil
			}).AnyTimes()
		return bct.computer.ComputeRepoEnvironmentVariablesValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoEnvironmentVariables_KeyView](
				(&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName("macos"),
			),
			e,
		)
	}
	requireVariables := func(t *testing.T, want variables, got model_analysis.PatchedRepoEnvironmentVariablesValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoEnvironmentVariables_ValueBuilder {
			return (&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(newEnvironmentVariableList(want))
		}, got)
	}

	t.Run("MissingDependencies", func(t *testing.T) {
		// All dependencies should be requested before
		// returning, so that they can be computed in parallel.
		e := NewMockRepoEnvironmentVariablesEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(nil, false)
		e.EXPECT().GetBuildSpecificationValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{})
		e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := bct.computer.ComputeRepoEnvironmentVariablesValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoEnvironmentVariables_KeyView](
				(&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName("macos"),
			),
			e,
		)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("NoPlatformVariables", func(t *testing.T) {
		// Without any variables of its own, the repo platform
		// observes the ones provided through --repo_env.
		common := variables{{"HOME", "/root"}, {"PATH", "/usr/bin:/bin"}}
		value, err := compute(common, nil)
		require.NoError(t, err)
		requireVariables(t, common, value)
	})

	t.Run("PlatformVariablesTakePrecedence", func(t *testing.T) {
		value, err := compute(
			variables{{"HOME", "/root"}, {"NETRC", "/root/.netrc"}, {"PATH", "/usr/bin:/bin"}},
			variables{{"DEVELOPER_DIR", "/Applications/Xcode.app"}, {"PATH", "/opt/homebrew/bin:/usr/bin:/bin"}, {"TMPDIR", "/private/tmp"}},
		)
		require.NoError(t, err)
		requireVariables(t, variables{
			{"DEVELOPER_DIR", "/Applications/Xcode.app"},
			{"HOME", "/root"},
			{"NETRC", "/root/.netrc"},
			{"PATH", "/opt/homebrew/bin:/usr/bin:/bin"},
			{"TMPDIR", "/private/tmp"},
		}, value)
	})

	t.Run("OnlyPlatformVariables", func(t *testing.T) {
		platform := variables{{"PATH", "/opt/homebrew/bin"}}
		value, err := compute(nil, platform)
		require.NoError(t, err)
		requireVariables(t, platform, value)
	})
}
