package analysis_test

import (
	"testing"

	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRegisteredRepoPlatformOperatingSystem(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	// newRepoPlatformValue creates the value of RegisteredRepoPlatform
	// for a repo platform having the provided properties.
	newRepoPlatformValue := func(execPKIXPublicKey, osArch, osName string) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).
					SetExecPkixPublicKey([]byte(execPKIXPublicKey)).
					SetOperatingSystem(
						(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
							SetArch(osArch).
							SetName(osName).
							Build(),
					).
					Build(),
			)
		})
	}
	expectGetRegisteredRepoPlatformValue := func(e *MockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetRegisteredRepoPlatformValue(eqKey((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName("macos")))
	}
	computeOperatingSystem := func(e *MockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting) (model_analysis.PatchedRegisteredRepoPlatformOperatingSystemValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRegisteredRepoPlatformOperatingSystemValue(
			ctx,
			testBuilderView[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyView](
				(&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder{}).SetRepoPlatformName("macos"),
			),
			e,
		)
	}
	// requireOperatingSystem requires that the value contains the
	// provided architecture and operating system name.
	requireOperatingSystem := func(t *testing.T, arch, name string, got model_analysis.PatchedRegisteredRepoPlatformOperatingSystemValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
				SetOperatingSystem(
					(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
						SetArch(arch).
						SetName(name).
						Build(),
				)
		}, got)
	}

	t.Run("MissingDependency", func(t *testing.T) {
		e := NewMockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeOperatingSystem(e)
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Values", func(t *testing.T) {
		// The architecture and the name of the operating system
		// should be copied from the repo platform.
		for _, osArch := range []string{"aarch64", "amd64"} {
			for _, osName := range []string{"linux", "mac os x"} {
				e := NewMockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
				expectGetRegisteredRepoPlatformValue(e).Return(newRepoPlatformValue("key", osArch, osName))

				value, err := computeOperatingSystem(e)
				require.NoError(t, err)
				requireOperatingSystem(t, osArch, osName, value)
			}
		}
	})

	t.Run("NotAnnounced", func(t *testing.T) {
		// Repo platforms don't need to announce an operating
		// system.
		e := NewMockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
		expectGetRegisteredRepoPlatformValue(e).Return(newBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatform_ValueBuilder {
			return (&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).SetName("macos").Build(),
			)
		}))

		value, err := computeOperatingSystem(e)
		require.NoError(t, err)
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder {
			return &model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}
		}, value)
	})

	t.Run("IndependentOfOtherProperties", func(t *testing.T) {
		// Repo platforms that only differ in their public keys
		// should yield the same value, so that module extensions
		// and repository rules that only read repository_os.arch
		// and repository_os.name remain cached when those change.
		for _, repoPlatformValue := range []model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree]{
			newRepoPlatformValue(
				"key1",
				"amd64",
				"linux",
			),
			newRepoPlatformValue(
				"key2",
				"amd64",
				"linux",
			),
		} {
			e := NewMockRegisteredRepoPlatformOperatingSystemEnvironmentForTesting(ctrl)
			expectGetRegisteredRepoPlatformValue(e).Return(repoPlatformValue)

			value, err := computeOperatingSystem(e)
			require.NoError(t, err)
			requireOperatingSystem(t, "amd64", "linux", value)
		}
	})
}
