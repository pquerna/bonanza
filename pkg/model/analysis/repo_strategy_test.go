package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoStrategy(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	const gitRepository = "@@bazel_tools+//tools/build_defs/repo:git.bzl%git_repository"

	// entries are pairs of a rule and the name of a repo platform,
	// sorted by rule.
	type entries [][2]string
	newBuildSpecificationValue := func(defaultRepoPlatformName string, es entries) model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			built := make([]protorecord.Built[model_analysis_pb.BuildSpecification_Value_RepoStrategy_EntryView], 0, len(es))
			for _, e := range es {
				built = append(built, (&model_analysis_pb.BuildSpecification_Value_RepoStrategy_EntryBuilder{}).
					SetRule(e[0]).
					SetRepoPlatformName(e[1]).
					Build())
			}
			return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoStrategy(
				(&model_analysis_pb.BuildSpecification_Value_RepoStrategyBuilder{}).
					SetDefaultRepoPlatformName(defaultRepoPlatformName).
					SetEntries(protorecord.BuildRepeatedMessage(built...)).
					Build(),
			)
		})
	}
	compute := func(buildSpecification model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree], identifier string) (model_analysis.PatchedRepoStrategyValue[model_core.CreatedObjectTree], error) {
		e := NewMockRepoStrategyEnvironmentForTesting(ctrl)
		e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{})).Return(buildSpecification)
		return bct.computer.ComputeRepoStrategyValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoStrategy_KeyView](
				(&model_analysis_pb.RepoStrategy_KeyBuilder{}).SetIdentifier(identifier),
			),
			e,
		)
	}
	requireRepoPlatformName := func(t *testing.T, want string, got model_analysis.PatchedRepoStrategyValue[model_core.CreatedObjectTree], err error) {
		t.Helper()
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoStrategy_ValueBuilder {
			return (&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName(want)
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		_, err := compute(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{}, gitRepository)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Default", func(t *testing.T) {
		// Module extensions and repository rules for which no
		// entry is present are evaluated on the default.
		value, err := compute(newBuildSpecificationValue("default", nil), gitRepository)
		requireRepoPlatformName(t, "default", value, err)

		value, err = compute(newBuildSpecificationValue("none", entries{
			{"http_archive", "linux"},
			{"new_git_repository", "linux"},
		}), gitRepository)
		requireRepoPlatformName(t, "none", value, err)
	})

	t.Run("Name", func(t *testing.T) {
		// An entry for a name applies to every module extension
		// and repository rule having that name, regardless of
		// the file that declares it.
		buildSpecification := func() model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
			return newBuildSpecificationValue("none", entries{
				{"git_repository", "linux"},
				{"go_deps", "macos"},
			})
		}
		for identifier, want := range map[string]string{
			gitRepository: "linux",
			"@@rules_foo+//:repositories.bzl%git_repository": "linux",
			"@@gazelle+//:extensions.bzl%go_deps":            "macos",
			// Names need to match in full.
			"@@bazel_tools+//tools/build_defs/repo:git.bzl%new_git_repository": "none",
			"@@rules_foo+//:git_repository.bzl%fetch":                          "none",
		} {
			value, err := compute(buildSpecification(), identifier)
			requireRepoPlatformName(t, want, value, err)
		}
	})

	t.Run("IdentifierTakesPrecedenceOverName", func(t *testing.T) {
		buildSpecification := func() model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
			return newBuildSpecificationValue("default", entries{
				{gitRepository, "none"},
				{"git_repository", "linux"},
			})
		}
		value, err := compute(buildSpecification(), gitRepository)
		requireRepoPlatformName(t, "none", value, err)

		// The entry for the identifier does not apply to other
		// repository rules having the same name.
		value, err = compute(buildSpecification(), "@@rules_foo+//:repositories.bzl%git_repository")
		requireRepoPlatformName(t, "linux", value, err)
	})

	t.Run("UnrelatedEntries", func(t *testing.T) {
		// Build specifications that only differ in the entries
		// of other repository rules should yield the same
		// value, so that repos remain cached when those change.
		for _, es := range []entries{
			{{"git_repository", "linux"}},
			{{"git_repository", "linux"}, {"http_archive", "none"}},
			{{"@@rules_foo+//:repositories.bzl%git_repository", "none"}, {"git_repository", "linux"}},
		} {
			value, err := compute(newBuildSpecificationValue("default", es), gitRepository)
			requireRepoPlatformName(t, "linux", value, err)
		}
	})

	t.Run("NoDefault", func(t *testing.T) {
		_, err := compute(newBuildSpecificationValue("", nil), gitRepository)
		require.EqualError(t, err, "build specification does not provide a default repo strategy")
	})

	t.Run("InvalidIdentifier", func(t *testing.T) {
		_, err := compute(newBuildSpecificationValue("default", nil), "git_repository")
		require.ErrorContains(t, err, "invalid identifier: ")
	})
}

func TestRepoPlatformNone(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// The built-in repo platform without workers and properties
	// should not depend on the build specification, so that what
	// is evaluated on it yields the same results in all builds. The
	// mocks fail if any value is requested.
	t.Run("RegisteredRepoPlatform", func(t *testing.T) {
		value, err := bct.computer.ComputeRegisteredRepoPlatformValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredRepoPlatform_KeyView](
				(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("none"),
			),
			NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl),
		)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).SetName("none").Build(),
			)
		}, value)
	})

	t.Run("RepoEnvironmentVariables", func(t *testing.T) {
		// Not even the environment variables of --repo_env are
		// provided.
		value, err := bct.computer.ComputeRepoEnvironmentVariablesValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoEnvironmentVariables_KeyView](
				(&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName("none"),
			),
			NewMockRepoEnvironmentVariablesEnvironmentForTesting(ctrl),
		)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoEnvironmentVariables_ValueBuilder {
			return &model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}
		}, value)
	})

	t.Run("StableInputRootPath", func(t *testing.T) {
		// As there are no workers to ask, a fixed path should
		// be returned, without requesting anything that is
		// needed to run a command.
		e := NewMockStableInputRootPathEnvironmentForTesting(ctrl)
		e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("none"))).
			Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
				return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
					(&model_analysis_pb.RepoPlatformBuilder{}).SetName("none").Build(),
				)
			}))
		value, err := bct.computer.ComputeStableInputRootPathValue(
			ctx,
			testBuilderView[model_analysis_pb.StableInputRootPath_KeyView](
				(&model_analysis_pb.StableInputRootPath_KeyBuilder{}).SetRepoPlatformName("none"),
			),
			e,
		)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.StableInputRootPath_ValueBuilder {
			return (&model_analysis_pb.StableInputRootPath_ValueBuilder{}).SetInputRootPath("/input_root")
		}, value)
	})
}
