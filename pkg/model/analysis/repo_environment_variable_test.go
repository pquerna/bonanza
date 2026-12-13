package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestRepoEnvironmentVariable(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	newEnvironmentVariable := func(name, value string) *model_command_pb.EnvironmentVariableBuilder {
		return (&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value))
	}
	newEnvironmentVariablesLeaf := func(environmentVariable *model_command_pb.EnvironmentVariableBuilder) *model_command_pb.EnvironmentVariableListBuilder {
		return (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(environmentVariable.Build())
	}
	// newEnvironmentVariablesParent creates a parent node in a list
	// of environment variables, whose children are stored in a
	// separate object.
	newEnvironmentVariablesParent := func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree], environmentVariables ...*model_command_pb.EnvironmentVariableBuilder) *model_command_pb.EnvironmentVariableListBuilder {
		children := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environmentVariables))
		for _, environmentVariable := range environmentVariables {
			children = append(children, newEnvironmentVariablesLeaf(environmentVariable))
		}
		return (&model_command_pb.EnvironmentVariableListBuilder{}).
			SetParent((&model_command_pb.EnvironmentVariableList_ParentBuilder{}).
				SetReference(attachObject(patcher, newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[list_pb.ListView[model_command_pb.EnvironmentVariableListView]] {
					return (&list_pb.ListBuilder[model_command_pb.EnvironmentVariableListView]{}).SetElements(protorecord.BuildAll[model_command_pb.EnvironmentVariableListView](children)).Build()
				})).Build()).
				SetSummary((&model_command_pb.EnvironmentVariableListSummaryBuilder{}).SetFirstName(environmentVariables[0].GetName()).Build()).Build())
	}
	// newRepoEnvironmentVariablesValue creates the value of
	// RepoEnvironmentVariables containing the provided environment
	// variables.
	newRepoEnvironmentVariablesValue := func(environmentVariables func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree] {
		return newBuilderView[model_analysis_pb.RepoEnvironmentVariables_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoEnvironmentVariables_ValueBuilder {
			return setTestMessages(
				&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{},
				environmentVariables(patcher),
				(*model_analysis_pb.RepoEnvironmentVariables_ValueBuilder).SetEnvironmentVariables,
			)
		})
	}
	// newLeaves can be provided to newRepoEnvironmentVariablesValue()
	// to create a value whose environment variables are all stored in
	// the value itself.
	newLeaves := func(environmentVariables ...*model_command_pb.EnvironmentVariableBuilder) func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
		return func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			nodes := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(environmentVariables))
			for _, environmentVariable := range environmentVariables {
				nodes = append(nodes, newEnvironmentVariablesLeaf(environmentVariable))
			}
			return nodes
		}
	}
	expectGetActionEncodersObject := func(e *MockRepoEnvironmentVariableEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{}))
	}
	expectGetRepoEnvironmentVariablesValue := func(e *MockRepoEnvironmentVariableEnvironmentForTesting) *gomock.Call {
		return e.EXPECT().GetRepoEnvironmentVariablesValue(eqKey((&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName("macos")))
	}
	computeEnvironmentVariable := func(e *MockRepoEnvironmentVariableEnvironmentForTesting, name string) (model_analysis.PatchedRepoEnvironmentVariableValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRepoEnvironmentVariableValue(
			ctx,
			testBuilderView[model_analysis_pb.RepoEnvironmentVariable_KeyView](
				(&model_analysis_pb.RepoEnvironmentVariable_KeyBuilder{}).
					SetName(name).
					SetRepoPlatformName("macos"),
			),
			e,
		)
	}
	// requireEnvironmentVariable requires that the value contains the
	// provided environment variable, or none if nil.
	requireEnvironmentVariable := func(t *testing.T, want *model_command_pb.EnvironmentVariableBuilder, got model_analysis.PatchedRepoEnvironmentVariableValue[model_core.CreatedObjectTree]) {
		t.Helper()
		requireEqualPatchedBuilders(t, func(*model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
			return (&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).SetEnvironmentVariable(want.Build())
		}, got)
	}

	t.Run("MissingActionEncoders", func(t *testing.T) {
		// All dependencies should be requested before
		// returning, so that they can be computed in parallel.
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(nil, false)
		expectGetRepoEnvironmentVariablesValue(e).Return(newRepoEnvironmentVariablesValue(newLeaves(newEnvironmentVariable("HOME", "/root"))))

		_, err := computeEnvironmentVariable(e, "HOME")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("MissingEnvironmentVariables", func(t *testing.T) {
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRepoEnvironmentVariablesValue(e).Return(model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree]{})

		_, err := computeEnvironmentVariable(e, "HOME")
		require.Equal(t, evaluation.ErrMissingDependency, err)
	})

	t.Run("Found", func(t *testing.T) {
		// The environment variable should be returned as stored,
		// without expanding the directives contained in its
		// value.
		newJavaHome := func() *model_command_pb.EnvironmentVariableBuilder {
			return (&model_command_pb.EnvironmentVariableBuilder{}).
				SetName("JAVA_HOME").
				SetValue((&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/jdk").
							Build(),
					)).
					Build())
		}
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRepoEnvironmentVariablesValue(e).Return(newRepoEnvironmentVariablesValue(newLeaves(
			newEnvironmentVariable("HOME", "/root"),
			newJavaHome(),
			newEnvironmentVariable("PATH", "/usr/bin:/bin"),
		)))

		value, err := computeEnvironmentVariable(e, "JAVA_HOME")
		require.NoError(t, err)
		requireEnvironmentVariable(t, newJavaHome(), value)
	})

	t.Run("NotFound", func(t *testing.T) {
		// If the environment variable is absent, an empty value
		// should be returned, regardless of which other
		// environment variables are present. This prevents
		// dependents from being invalidated when those change.
		for _, environmentVariables := range [][]*model_command_pb.EnvironmentVariableBuilder{
			{newEnvironmentVariable("HOME", "/root")},
			{newEnvironmentVariable("JAVA", "/usr/bin/java"), newEnvironmentVariable("PATH", "/usr/bin:/bin")},
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRepoEnvironmentVariablesValue(e).Return(newRepoEnvironmentVariablesValue(newLeaves(environmentVariables...)))

			value, err := computeEnvironmentVariable(e, "JAVA_HOME")
			require.NoError(t, err)
			requireEnvironmentVariable(t, nil, value)
		}
	})

	t.Run("EmptyValue", func(t *testing.T) {
		// Environment variables that are set to the empty string
		// should be distinguishable from ones that are not set.
		e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
		expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
		expectGetRepoEnvironmentVariablesValue(e).Return(newRepoEnvironmentVariablesValue(newLeaves(
			newEnvironmentVariable("FOO", ""),
		)))

		value, err := computeEnvironmentVariable(e, "FOO")
		require.NoError(t, err)
		requireEnvironmentVariable(t, newEnvironmentVariable("FOO", ""), value)
		require.True(t, value.Message.HasEnvironmentVariable())
	})

	t.Run("Unrelated", func(t *testing.T) {
		// Lists that only differ in other environment variables
		// should yield the same value, so that dependents
		// remain cached when those change.
		for _, repoEnvironmentVariablesValue := range []model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree]{
			newRepoEnvironmentVariablesValue(newLeaves(
				newEnvironmentVariable("HOME", "/root"),
				newEnvironmentVariable("PATH", "/usr/bin:/bin"),
			)),
			newRepoEnvironmentVariablesValue(newLeaves(
				newEnvironmentVariable("HOME", "/root"),
				newEnvironmentVariable("PATH", "/usr/local/bin:/usr/bin:/bin"),
			)),
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRepoEnvironmentVariablesValue(e).Return(repoEnvironmentVariablesValue)

			value, err := computeEnvironmentVariable(e, "HOME")
			require.NoError(t, err)
			requireEnvironmentVariable(t, newEnvironmentVariable("HOME", "/root"), value)
		}
	})

	t.Run("InOtherObjects", func(t *testing.T) {
		// Lists of environment variables that are too large to
		// store in a single object are stored as B-trees, which
		// should be searched using the names of the first
		// environment variables in each object.
		repoEnvironmentVariablesValue := newRepoEnvironmentVariablesValue(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) []*model_command_pb.EnvironmentVariableListBuilder {
			return []*model_command_pb.EnvironmentVariableListBuilder{
				newEnvironmentVariablesParent(
					patcher,
					newEnvironmentVariable("HOME", "/root"),
					newEnvironmentVariable("LANG", "C"),
				),
				newEnvironmentVariablesParent(
					patcher,
					newEnvironmentVariable("PATH", "/usr/bin:/bin"),
					newEnvironmentVariable("TMPDIR", "/tmp"),
				),
			}
		})
		for name, want := range map[string]*model_command_pb.EnvironmentVariableBuilder{
			"HOME":   newEnvironmentVariable("HOME", "/root"),
			"LANG":   newEnvironmentVariable("LANG", "C"),
			"PATH":   newEnvironmentVariable("PATH", "/usr/bin:/bin"),
			"TMPDIR": newEnvironmentVariable("TMPDIR", "/tmp"),
			"A":      nil,
			"MAIL":   nil,
			"USER":   nil,
		} {
			e := NewMockRepoEnvironmentVariableEnvironmentForTesting(ctrl)
			expectGetActionEncodersObject(e).Return(bct.newActionEncoders(), true)
			expectGetRepoEnvironmentVariablesValue(e).Return(repoEnvironmentVariablesValue)

			value, err := computeEnvironmentVariable(e, name)
			require.NoError(t, err)
			requireEnvironmentVariable(t, want, value)
		}
	})
}
