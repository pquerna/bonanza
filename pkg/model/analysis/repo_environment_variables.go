package analysis

import (
	"context"
	"fmt"
	"iter"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRepoEnvironmentVariablesValue(ctx context.Context, key model_analysis_pb.RepoEnvironmentVariables_KeyView, e RepoEnvironmentVariablesEnvironment[TReference, TMetadata]) (PatchedRepoEnvironmentVariablesValue[TMetadata], error) {
	if key.GetRepoPlatformName() == noneRepoPlatformName {
		// Unlike Bazel, which provides --repo_env to all module
		// extensions and repository rules, the built-in repo
		// platform without properties has no environment
		// variables at all, so that what is evaluated on it
		// does not depend on --repo_env.
		return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}), nil
	}

	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !gotActionEncoders || !buildSpecification.IsSet() || !repoPlatform.IsSet() {
		return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// The environment variables provided through --repo_env apply
	// to all repo platforms. They don't depend on the workers of
	// the repo platform, so that module extensions and repository
	// rules can read them without the repo platform having any.
	commonEnvironmentVariables := model_core.Nested(buildSpecification, buildSpecification.Message.GetRepoEnvironmentVariables())
	platformEnvironmentVariables := model_core.Nested(repoPlatform, repoPlatform.Message.GetRepoPlatform().GetEnvironmentVariables())
	if platformEnvironmentVariables.Message.Len() == 0 {
		// The repo platform overrides nothing. Embed the list
		// as is.
		patcher := model_core.NewReferencePatcher[TMetadata]()
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(
				model_core.Patch(e, commonEnvironmentVariables).Merge(patcher),
			),
			patcher,
		), nil
	}

	// Merge both lists, which are both sorted by name. Environment
	// variables of the repo platform take precedence.
	builder := btree.NewBuilder(
		ctx,
		newActionBTreeOptions(actionEncoders.Encoder, c.referenceFormat, e),
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer builder.Discard()

	reader := actionEncoders.Readers.CommandEnvironmentVariableList
	var errCommon, errPlatform error
	nextCommon, stopCommon := iter.Pull(btree.AllLeaves(ctx, reader, commonEnvironmentVariables, &errCommon))
	defer stopCommon()
	nextPlatform, stopPlatform := iter.Pull(btree.AllLeaves(ctx, reader, platformEnvironmentVariables, &errPlatform))
	defer stopPlatform()
	common, gotCommon := nextCommon()
	platform, gotPlatform := nextPlatform()
	for gotCommon || gotPlatform {
		if gotPlatform && (!gotCommon || platform.Message.GetName() <= common.Message.GetName()) {
			name := platform.Message.GetName()
			if gotCommon && common.Message.GetName() == name {
				// Overridden by the repo platform.
				common, gotCommon = nextCommon()
			}
			if err := builder.PushLeaf(model_core.Patch(e, platform), name); err != nil {
				return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, err
			}
			platform, gotPlatform = nextPlatform()
		} else {
			if err := builder.PushLeaf(model_core.Patch(e, common), common.Message.GetName()); err != nil {
				return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, err
			}
			common, gotCommon = nextCommon()
		}
	}
	if errCommon != nil {
		return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, errCommon
	}
	if errPlatform != nil {
		return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, errPlatform
	}

	list, err := builder.FinalizeList()
	if err != nil {
		return PatchedRepoEnvironmentVariablesValue[TMetadata]{}, err
	}
	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{}).SetEnvironmentVariables(
			buildAllPatched(list).Merge(patcher),
		),
		patcher,
	), nil
}

// RepoEnvironmentVariablesEnvironmentForTesting is used to generate
// mocks for testing ComputeRepoEnvironmentVariablesValue().
type RepoEnvironmentVariablesEnvironmentForTesting RepoEnvironmentVariablesEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// getRepoEnvironmentVariables returns the environment variables of
// module extensions and repository rules as a map. String templates
// contained in their values are expanded, using the stable input root
// path of the repo platform as the absolute path of the input root.
// This path is only obtained if any of the values actually reference
// it.
func getRepoEnvironmentVariables[TReference any](
	ctx context.Context,
	reader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_command_pb.EnvironmentVariableListView]],
	repoEnvironmentVariables model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, TReference],
	getInputRootAbsolutePath func() (string, error),
) (map[string]string, error) {
	environment := map[string]string{}
	var errIter error
	for environmentVariable := range btree.AllLeaves(ctx, reader, model_core.Nested(repoEnvironmentVariables, repoEnvironmentVariables.Message.GetEnvironmentVariables()), &errIter) {
		name := environmentVariable.Message.GetName()
		value, err := model_command.ExpandStringTemplate(environmentVariable.Message.GetValue(), getInputRootAbsolutePath)
		if err != nil {
			return nil, fmt.Errorf("environment variable %#v: %w", name, err)
		}
		environment[name] = value
	}
	if errIter != nil {
		return nil, errIter
	}
	return environment, nil
}
