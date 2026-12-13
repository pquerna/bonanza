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

func TestRegisteredRepoPlatform(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newDefault := func() *model_analysis_pb.RepoPlatformBuilder {
		return (&model_analysis_pb.RepoPlatformBuilder{}).
			SetName("default").
			SetExecPkixPublicKey([]byte("default key")).
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch("amd64").
					SetName("linux").
					Build(),
			)
	}
	newMacOS := func() *model_analysis_pb.RepoPlatformBuilder {
		return (&model_analysis_pb.RepoPlatformBuilder{}).
			SetName("macos").
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch("aarch64").
					SetName("mac os x").
					Build(),
			)
	}
	// The build specification provides repo platforms sorted by
	// name.
	expectGetBuildSpecificationValue := func(e *MockRegisteredRepoPlatformEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetBuildSpecificationValue(eqKey(&model_analysis_pb.BuildSpecification_KeyBuilder{}))
	}
	newBuildSpecificationValue := func() model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.BuildSpecification_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.BuildSpecification_ValueBuilder {
			return (&model_analysis_pb.BuildSpecification_ValueBuilder{}).SetRepoPlatforms(
				protorecord.BuildRepeatedMessage(
					newDefault().Build(),
					newMacOS().Build(),
				),
			)
		})
	}
	compute := func(e *MockRegisteredRepoPlatformEnvironmentForTesting, name string) (model_analysis.PatchedRegisteredRepoPlatformValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredRepoPlatformValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredRepoPlatform_KeyView](
				(&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(name),
			),
			e,
		)
	}
	requireRepoPlatform := func(t *testing.T, want *model_analysis_pb.RepoPlatformBuilder, got model_analysis.PatchedRegisteredRepoPlatformValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(want.Build())
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(model_core.Message[model_analysis_pb.BuildSpecification_ValueView, model_core.CreatedObjectTree]{})

		_, err := compute(e, "default")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Default", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		value, err := compute(e, "default")
		require.NoError(t, err)
		requireRepoPlatform(t, newDefault(), value)
	})

	t.Run("Named", func(t *testing.T) {
		// Repo platforms don't need to have workers.
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		value, err := compute(e, "macos")
		require.NoError(t, err)
		requireRepoPlatform(t, newMacOS(), value)
	})

	t.Run("NotProvided", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformEnvironmentForTesting(ctrl)
		expectGetBuildSpecificationValue(e).Return(newBuildSpecificationValue())

		_, err := compute(e, "freebsd")
		require.EqualError(t, err, "repo platform \"freebsd\" is not provided by the build specification")
	})
}
