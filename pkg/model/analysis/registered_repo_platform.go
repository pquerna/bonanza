package analysis

import (
	"context"
	"fmt"
	"sort"
	"strings"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func (baseComputer[TReference, TMetadata]) ComputeRegisteredRepoPlatformValue(ctx context.Context, key model_analysis_pb.RegisteredRepoPlatform_KeyView, e RegisteredRepoPlatformEnvironment[TReference, TMetadata]) (PatchedRegisteredRepoPlatformValue[TMetadata], error) {
	name := key.GetName()
	if name == noneRepoPlatformName {
		// Built-in repo platform that has no workers and no
		// properties. As it doesn't depend on the build
		// specification, module extensions and repository rules
		// evaluated on it yield the same results in all builds.
		return model_core.NewSimplePatchedMessage[TMetadata](
			(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
				(&model_analysis_pb.RepoPlatformBuilder{}).SetName(noneRepoPlatformName).Build(),
			),
		), nil
	}

	buildSpecification := e.GetBuildSpecificationValue(&model_analysis_pb.BuildSpecification_KeyBuilder{})
	if !buildSpecification.IsSet() {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Repo platforms are provided by the client through the
	// --repo_platform* command line flags, sorted by name.
	repoPlatforms := buildSpecification.Message.GetRepoPlatforms()
	index, ok := sort.Find(
		repoPlatforms.Len(),
		func(i int) int { return strings.Compare(name, repoPlatforms.At(i).GetName()) },
	)
	if !ok {
		return PatchedRegisteredRepoPlatformValue[TMetadata]{}, fmt.Errorf("repo platform %#v is not provided by the build specification", name)
	}
	repoPlatform := repoPlatforms.At(index)

	patcher := model_core.NewReferencePatcher[TMetadata]()
	return model_core.NewPatchedMessage(
		(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
			model_core.Patch(e, model_core.Nested(buildSpecification, repoPlatform)).Merge(patcher),
		),
		patcher,
	), nil
}

const (
	// defaultRepoPlatformName is the name of the repo platform
	// that the --repo_platform* flags that don't name a repo
	// platform apply to. Files captured from it are placed in
	// copied_from_repo_platform.
	defaultRepoPlatformName = "default"
	// noneRepoPlatformName is the name of the built-in repo
	// platform that has no workers and no properties.
	//
	// Unlike Bazel, in which module extensions and repository rules
	// always observe the host on which Bazel runs, this allows them
	// to be evaluated without depending on any host.
	noneRepoPlatformName = "none"
)

// getRepoPlatformExecPKIXPublicKey returns the public key of the
// workers of a repo platform, which is needed to run commands on it.
func getRepoPlatformExecPKIXPublicKey(repoPlatform model_analysis_pb.RepoPlatformView) ([]byte, error) {
	execPKIXPublicKey := repoPlatform.GetExecPkixPublicKey()
	if len(execPKIXPublicKey) == 0 {
		return nil, fmt.Errorf("repo platform %#v has no workers, meaning commands cannot be run on it", repoPlatform.GetName())
	}
	return execPKIXPublicKey, nil
}

// RegisteredRepoPlatformEnvironmentForTesting is used to generate
// mocks for testing ComputeRegisteredRepoPlatformValue().
type RegisteredRepoPlatformEnvironmentForTesting RegisteredRepoPlatformEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
