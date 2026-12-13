package analysis

import (
	"context"
	"errors"
	"fmt"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

func (c *baseComputer[TReference, TMetadata]) ComputeRepoPlatformHostPathValue(ctx context.Context, key model_analysis_pb.RepoPlatformHostPath_KeyView, e RepoPlatformHostPathEnvironment[TReference, TMetadata]) (PatchedRepoPlatformHostPathValue[TMetadata], error) {
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryCreationParametersMessage := e.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParametersMessage := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	repoEnvironmentVariables := e.GetRepoEnvironmentVariablesValue((&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName(key.GetRepoPlatformName()))
	repoPlatform := e.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(key.GetRepoPlatformName()))
	if !gotActionEncoders ||
		!gotDirectoryCreationParameters ||
		!directoryCreationParametersMessage.IsSet() ||
		!gotDirectoryReaders ||
		!fileCreationParametersMessage.IsSet() ||
		!repoEnvironmentVariables.IsSet() ||
		!repoPlatform.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	execPKIXPublicKey, err := getRepoPlatformExecPKIXPublicKey(repoPlatform.Message.GetRepoPlatform())
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}

	referenceFormat := c.referenceFormat
	environmentVariableList := model_core.Patch(e, model_core.Nested(repoEnvironmentVariables, repoEnvironmentVariables.Message.GetEnvironmentVariables()))

	// Request that the worker captures a given path. Instead of
	// letting the operating system resolve the path, it is resolved
	// one component at a time, so that symbolic links that are
	// encountered can be captured as well.
	outputPathPattern, err := model_command.PrependDirectoryToPathPattern(
		ctx,
		newActionBTreeOptions(actionEncoders.Encoder, referenceFormat, e),
		repoPlatformHostPathOutputFilename,
		model_command.NewPathPatternMatchingEverything[TMetadata](),
	)
	if err != nil {
		environmentVariableList.Discard()
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}
	command, err := buildCommand(
		ctx,
		actionEncoders.Encoder,
		referenceFormat,
		e,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory((*path.Trace)(nil).GetUNIXString()),
		model_core.Nested(directoryCreationParametersMessage, directoryCreationParametersMessage.Message.GetDirectoryCreationParameters()),
		model_core.Nested(fileCreationParametersMessage, fileCreationParametersMessage.Message.GetFileCreationParameters()),
		newPlainArgumentList[TMetadata]("sh", "-c", repoPlatformHostPathCaptureScript, "sh", key.GetAbsolutePath()),
		environmentVariableList,
		outputPathPattern,
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}
	createdCommand, err := actionEncoders.Writers.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	// We can assume that paths outside the input root do not
	// resolve to any location inside the input root. It should
	// therefore be fine to run these actions with an empty input
	// root.
	inputRootReference, err := c.createMerkleTreeFromChangeTrackingDirectory(
		ctx,
		e,
		&changeTrackingDirectory[TReference, TMetadata]{},
		directoryCreationParameters,
		directoryReaders,
		/* fileCreationParameters = */ nil,
		/* patchedFiles = */ nil,
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(ctx, e)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := actionEncoders.Writers.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.SuccessfulActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(ctx, createdAction, e)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(600).Build()).Build()), nil
	})
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to create action result key: %w", err)
	}
	actionResult := e.GetSuccessfulActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	outputs, err := model_parser.MaybeDereference(ctx, directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	outputDirectory, err := model_filesystem.DirectoryLookupChild(
		ctx,
		directoryReaders.DirectoryEntries,
		model_core.Nested(outputs, outputs.Message.GetOutputRoot()),
		path.MustNewComponent(repoPlatformHostPathOutputFilename),
	)
	if err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to look up output directory: %w", err)
	}
	if !outputDirectory.IsSet() {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, errors.New("action did not yield an output directory")
	}

	// Merge the captured file or directory and the symbolic links
	// that were followed into a single root directory.
	loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}
	var rootDirectory changeTrackingDirectory[TReference, TMetadata]
	for _, name := range []string{"captured", "symlinks"} {
		directory, err := model_filesystem.DirectoryLookupChild(ctx, directoryReaders.DirectoryEntries, outputDirectory, path.MustNewComponent(name))
		if err != nil {
			return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to look up %#v directory: %w", name, err)
		}
		if directory.IsSet() {
			if err := rootDirectory.mergeDirectoryMessage(newUnmodifiedDirectoryFromContents(directory), loadOptions); err != nil {
				return PatchedRepoPlatformHostPathValue[TMetadata]{}, fmt.Errorf("failed to merge %#v directory: %w", name, err)
			}
		}
	}

	if err := rewriteRepoPlatformSymlinks(&rootDirectory, loadOptions, path.ForwardPath{}); err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}

	group, groupCtx := errgroup.WithContext(ctx)
	var createdRootDirectory model_filesystem.CreatedDirectory[TMetadata]
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree(
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			directoryCreationParameters,
			&capturableChangeTrackingDirectory[TReference, TMetadata]{
				options: &capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
					context:                groupCtx,
					directoryEntriesReader: directoryReaders.DirectoryEntries,
					objectCapturer:         e,
				},
				directory: &rootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedRepoPlatformHostPathValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.RepoPlatformHostPath_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	return model_core.NewPatchedMessage(value, patcher), nil
}

// repoPlatformHostPathOutputFilename is the name of the directory in
// which the action run by RepoPlatformHostPath stores its results.
const repoPlatformHostPathOutputFilename = "output"

// repoPlatformHostPathCaptureScript is a shell script that is run by
// RepoPlatformHostPath to capture a path on a worker of the repo
// platform. It resolves the path one component at a time. Any symbolic
// links that are encountered are recreated in "output/symlinks" at
// their original location, while the file or directory that the path
// resolves to is copied to "output/captured" without following any
// symbolic links contained in it.
//
// Paths that cannot be resolved (e.g., because they don't exist, or
// contain a cycle of symbolic links) yield the symbolic links that were
// encountered before resolution failed.
const repoPlatformHostPathCaptureScript = `set -eu
remaining=$1
current=
symlinks=0
mkdir -p output/captured output/symlinks
capture() {
	mkdir -p "output/captured${1%/*}"
	cp -RP "$1" "output/captured$1"
	exit 0
}
while [ -n "$remaining" ]; do
	case $remaining in
	*/*)
		component=${remaining%%/*}
		remaining=${remaining#*/}
		;;
	*)
		component=$remaining
		remaining=
		;;
	esac
	case $component in
	'' | .) ;;
	..) current=${current%/*} ;;
	*)
		candidate=$current/$component
		if [ -L "$candidate" ]; then
			symlinks=$((symlinks + 1))
			[ "$symlinks" -le 40 ] || exit 0
			target=$(readlink "$candidate")
			mkdir -p "output/symlinks$current"
			[ -L "output/symlinks$candidate" ] || ln -s "$target" "output/symlinks$candidate"
			case $target in
			/*) current= ;;
			esac
			remaining=$target${remaining:+/$remaining}
		elif [ -z "$remaining" ]; then
			[ -e "$candidate" ] || exit 0
			capture "$candidate"
		elif [ -d "$candidate" ]; then
			mkdir -p "output/symlinks$candidate"
			current=$candidate
		else
			exit 0
		fi
		;;
	esac
done
[ -z "$current" ] || capture "$current"
`

// rewriteRepoPlatformSymlinks traverses the root directory of the
// file system of the repo platform, and rewrites the targets of all
// symbolic links, so that they no longer contain absolute paths or
// have leading ".." components that escape the root directory.
//
// Targets containing ".." components following other components (e.g.,
// "a/../../b") may still escape the root directory, depending on what
// the preceding components resolve to. These can only be resolved once
// the closure of the captured path is known. Their maximum symlink
// escapement levels are unbounded, allowing SourceTree to find them.
func rewriteRepoPlatformSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	d *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	dPath path.ForwardPath,
) error {
	if d.maximumSymlinkEscapementLevelsAtMost(uint32(len(dPath.ToList()))) {
		return nil
	}
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		symlinkPath, err := getRepoPlatformAbsolutePath(dPath.Append(name))
		if err != nil {
			return err
		}
		// Symbolic links are captured at their real
		// locations, meaning the components of the path of
		// the directory containing them are directories.
		newTarget, err := getRelativeSymlinkTarget(dPath, target, dPath)
		if err != nil {
			return fmt.Errorf("invalid target for symbolic link %#v: %w", symlinkPath, err)
		}
		d.symlinks[name] = newTarget
	}
	for name, child := range d.directories {
		if err := rewriteRepoPlatformSymlinks(child, loadOptions, dPath.Append(name)); err != nil {
			return err
		}
	}
	return nil
}

// RepoPlatformHostPathEnvironmentForTesting is used to generate mocks
// for testing ComputeRepoPlatformHostPathValue().
type RepoPlatformHostPathEnvironmentForTesting RepoPlatformHostPathEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
