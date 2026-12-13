package analysis

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/label"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/starlark/unpack"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/kballard/go-shellquote"
)

// repoRuleStableInputRootPathUUID is a randomly generated UUID that is
// sent to workers for all actions that belong to repository rules and
// module extensions. This causes the working directory path of these
// actions to be stable.
const repoRuleStableInputRootPathUUID = "c6add83b-eeae-4755-9dde-68ad80fed342"

type moduleOrRepositoryContextEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectCapturer[TReference, TMetadata]

	ActionEncodersObjectGetter[TReference, TMetadata]
	ActionResultValueGetter[TReference, TMetadata]
	ArchiveContentsValueGetter[TReference, TMetadata]
	DirectoryCreationParametersObjectGetter
	DirectoryCreationParametersValueGetter[TReference]
	DirectoryAccessParametersObjectGetter[TReference]
	FileCreationParametersObjectGetter
	FileCreationParametersValueGetter[TReference]
	FileAccessParametersObjectGetter[TReference]
	HTTPArchiveContentsValueGetter[TReference]
	HTTPFileContentsValueGetter[TReference]
	RegisteredRepoPlatformValueGetter[TReference]
	RegisteredRepoPlatformOperatingSystemValueGetter[TReference]
	RepoEnvironmentVariableValueGetter[TReference]
	RepoEnvironmentVariablesValueGetter[TReference]
	RepoStrategyValueGetter[TReference]
	SourceTreeValueGetter[TReference]
	RootModuleValueGetter[TReference]
	StableInputRootPathObjectGetter
	SuccessfulActionResultValueGetter[TReference, TMetadata]
}

type moduleOrRepositoryContext[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	computer               *baseComputer[TReference, TMetadata]
	context                context.Context
	environment            moduleOrRepositoryContextEnvironment[TReference, TMetadata]
	subdirectoryComponents []path.Component

	// The kind ("module extension" or "repository rule") and the
	// canonical Starlark identifier of what is evaluated using this
	// context. The latter determines the repo platform on which it
	// is evaluated.
	kind       string
	identifier string
	// The name of the repo platform on which the module extension
	// or repository rule is evaluated. It is empty until
	// maybeGetRepoPlatformName() has obtained it.
	repoPlatformName string

	actionEncoder                      model_encoding.DeterministicBinaryEncoder
	actionWriters                      *ActionWriters[TMetadata]
	actionReaders                      *ActionReaders[TReference]
	defaultWorkingDirectoryPath        *model_starlark.BarePath
	directoryCreationParameters        *model_filesystem.DirectoryCreationParameters
	directoryCreationParametersMessage model_core.Message[model_filesystem_pb.DirectoryCreationParametersView, TReference]
	directoryLoadOptions               *changeTrackingDirectoryLoadOptions[TReference]
	directoryReaders                   *DirectoryReaders[TReference]
	externalPath                       *model_starlark.BarePath
	fileCreationParameters             *model_filesystem.FileCreationParameters
	fileCreationParametersMessage      model_core.Message[model_filesystem_pb.FileCreationParametersView, TReference]
	fileReader                         *model_filesystem.FileReader[TReference]
	pathUnpackerInto                   unpack.UnpackerInto[*model_starlark.BarePath]
	repoEnvironmentVariables           map[string]string
	repoEnvironmentVariablesValue      model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, TReference]
	repoPlatform                       model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, TReference]
	stableInputRootPath                *model_starlark.BarePath
	virtualRootScopeWalkerFactory      *path.VirtualRootScopeWalkerFactory

	inputRootDirectory *changeTrackingDirectory[TReference, TMetadata]
	// Names of repos whose source trees have been merged into the
	// input root directory. Source trees may also contain parts of
	// other repos, meaning the presence of external/${repo} in the
	// input root does not imply that the repo is present in full.
	addedExternalRepos map[path.Component]struct{}
	// Paths on the repo platform whose source trees have been
	// merged into the input root directory.
	addedRepoPlatformPaths map[string]struct{}
	patchedFiles           filesystem.FileReader
	patchedFilesWriter     *model_filesystem.SectionWriter
}

func (c *baseComputer[TReference, TMetadata]) newModuleOrRepositoryContext(ctx context.Context, e moduleOrRepositoryContextEnvironment[TReference, TMetadata], subdirectoryComponents []path.Component, kind, identifier string) (*moduleOrRepositoryContext[TReference, TMetadata], error) {
	return &moduleOrRepositoryContext[TReference, TMetadata]{
		computer:               c,
		context:                ctx,
		environment:            e,
		subdirectoryComponents: subdirectoryComponents,
		kind:                   kind,
		identifier:             identifier,

		inputRootDirectory:     &changeTrackingDirectory[TReference, TMetadata]{},
		addedExternalRepos:     map[path.Component]struct{}{},
		addedRepoPlatformPaths: map[string]struct{}{},
	}, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) release() {
	if mrc.patchedFiles != nil {
		mrc.patchedFiles.Close()
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) resolveRepoDirectory() (*changeTrackingDirectory[TReference, TMetadata], error) {
	repoDirectory := mrc.inputRootDirectory
	for _, component := range mrc.subdirectoryComponents {
		childDirectory, ok := repoDirectory.directories[component]
		if !ok {
			return nil, errors.New("repository rule removed its own repository directory")
		}
		repoDirectory = childDirectory
	}
	return repoDirectory, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetActionEncoder() {
	if mrc.actionEncoder == nil {
		if v, ok := mrc.environment.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{}); ok {
			mrc.actionEncoder = v.Encoder
			mrc.actionReaders = &v.Readers
			mrc.actionWriters = &v.Writers
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryCreationParameters() {
	mrc.maybeGetDirectoryReaders()
	if mrc.directoryCreationParameters == nil {
		if v, ok := mrc.environment.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}); ok {
			mrc.directoryCreationParameters = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryCreationParametersMessage() {
	if !mrc.directoryCreationParametersMessage.IsSet() {
		if v := mrc.environment.GetDirectoryCreationParametersValue(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{}); v.IsSet() {
			mrc.directoryCreationParametersMessage = model_core.Nested(v, v.Message.GetDirectoryCreationParameters())
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetDirectoryReaders() {
	if mrc.directoryReaders == nil {
		if v, ok := mrc.environment.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{}); ok {
			mrc.directoryReaders = v
			mrc.directoryLoadOptions = &changeTrackingDirectoryLoadOptions[TReference]{
				context:                mrc.context,
				directoryEntriesReader: v.DirectoryEntries,
			}
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileCreationParameters() {
	if mrc.fileCreationParameters == nil {
		if v, ok := mrc.environment.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{}); ok {
			mrc.fileCreationParameters = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileCreationParametersMessage() {
	if !mrc.fileCreationParametersMessage.IsSet() {
		if v := mrc.environment.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{}); v.IsSet() {
			mrc.fileCreationParametersMessage = model_core.Nested(v, v.Message.GetFileCreationParameters())
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetFileReader() {
	if mrc.fileReader == nil {
		if v, ok := mrc.environment.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{}); ok {
			mrc.fileReader = v
		}
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeInitializePatchedFiles() error {
	if mrc.patchedFiles == nil {
		patchedFiles, err := mrc.computer.filePool.NewFile(pool.ZeroHoleSource, 0)
		if err != nil {
			return err
		}
		mrc.patchedFiles = patchedFiles
		mrc.patchedFilesWriter = model_filesystem.NewSectionWriter(patchedFiles)
	}
	return nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoEnvironmentVariables() error {
	if mrc.repoEnvironmentVariables == nil {
		mrc.maybeGetActionEncoder()
		mrc.maybeGetRepoEnvironmentVariablesValue()
		if mrc.actionReaders == nil || !mrc.repoEnvironmentVariablesValue.IsSet() {
			return evaluation.ErrMissingDependency
		}
		environment, err := getRepoEnvironmentVariables(
			mrc.context,
			mrc.actionReaders.CommandEnvironmentVariableList,
			mrc.repoEnvironmentVariablesValue,
			mrc.getStableInputRootPathString,
		)
		if err != nil {
			return err
		}
		mrc.repoEnvironmentVariables = environment
	}
	return nil
}

// maybeGetRepoPlatformName obtains the name of the repo platform on
// which the module extension or repository rule is evaluated. This is
// only requested once a property of the repo platform is needed, so
// that module extensions and repository rules that need none don't
// depend on it.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoPlatformName() error {
	if mrc.repoPlatformName == "" {
		repoStrategy := mrc.environment.GetRepoStrategyValue(
			(&model_analysis_pb.RepoStrategy_KeyBuilder{}).SetIdentifier(mrc.identifier),
		)
		if !repoStrategy.IsSet() {
			return evaluation.ErrMissingDependency
		}
		mrc.repoPlatformName = repoStrategy.Message.GetRepoPlatformName()
	}
	return nil
}

// repoPlatformHasWorkers returns whether the repo platform has
// workers, on which commands can be run and from which files can be
// captured.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) repoPlatformHasWorkers() (bool, error) {
	mrc.maybeGetRepoPlatform()
	if !mrc.repoPlatform.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	return len(mrc.repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()) > 0, nil
}

// getRepoPlatformExecPKIXPublicKey returns the public key of the
// workers of the repo platform, which is needed to run commands on it.
//
// Unlike Bazel, in which a host is always present, repo platforms
// don't need to have workers. The error that is returned if there are
// none states how to place the module extension or repository rule on
// a repo platform that has them.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoPlatformExecPKIXPublicKey() ([]byte, error) {
	mrc.maybeGetRepoPlatform()
	if !mrc.repoPlatform.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	execPKIXPublicKey := mrc.repoPlatform.Message.GetRepoPlatform().GetExecPkixPublicKey()
	if len(execPKIXPublicKey) == 0 {
		rule := mrc.identifier
		if identifier, err := label.NewCanonicalStarlarkIdentifier(rule); err == nil {
			rule = identifier.GetStarlarkIdentifier().String()
		}
		return nil, fmt.Errorf(
			"%s %#v is evaluated on repo platform %#v, which has no workers to run commands on or to capture files from; use --repo_strategy=%s=<platform> to evaluate it on a repo platform that has workers",
			mrc.kind,
			mrc.identifier,
			mrc.repoPlatformName,
			rule,
		)
	}
	return execPKIXPublicKey, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoEnvironmentVariablesValue() {
	if !mrc.repoEnvironmentVariablesValue.IsSet() && mrc.maybeGetRepoPlatformName() == nil {
		mrc.repoEnvironmentVariablesValue = mrc.environment.GetRepoEnvironmentVariablesValue((&model_analysis_pb.RepoEnvironmentVariables_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName))
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetRepoPlatform() {
	if !mrc.repoPlatform.IsSet() && mrc.maybeGetRepoPlatformName() == nil {
		mrc.repoPlatform = mrc.environment.GetRegisteredRepoPlatformValue((&model_analysis_pb.RegisteredRepoPlatform_KeyBuilder{}).SetName(mrc.repoPlatformName))
	}
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeGetStableInputRootPath() error {
	if mrc.virtualRootScopeWalkerFactory == nil {
		if err := mrc.maybeGetRepoPlatformName(); err != nil {
			return err
		}
		stableInputRootPath, ok := mrc.environment.GetStableInputRootPathObject((&model_analysis_pb.StableInputRootPath_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName))
		if !ok {
			return evaluation.ErrMissingDependency
		}

		defaultWorkingDirectoryPath := stableInputRootPath
		for _, component := range mrc.subdirectoryComponents {
			defaultWorkingDirectoryPath = defaultWorkingDirectoryPath.Append(component)
		}

		virtualRootScopeWalkerFactory, err := path.NewVirtualRootScopeWalkerFactory(stableInputRootPath, nil)
		if err != nil {
			return err
		}

		mrc.defaultWorkingDirectoryPath = defaultWorkingDirectoryPath
		mrc.stableInputRootPath = stableInputRootPath

		externalPath := stableInputRootPath.Append(model_starlark.ComponentExternal)
		mrc.externalPath = externalPath

		mrc.pathUnpackerInto = &externalRepoAddingPathUnpackerInto[TReference, TMetadata]{
			context: mrc,
			base: model_starlark.NewPathOrLabelOrStringUnpackerInto[TReference, TMetadata](
				func(canonicalRepo label.CanonicalRepo) (*model_starlark.BarePath, error) {
					// Map labels to paths under external/${repo}.
					return externalPath.Append(path.MustNewComponent(canonicalRepo.String())), nil
				},
				defaultWorkingDirectoryPath,
			),
		}
		mrc.virtualRootScopeWalkerFactory = virtualRootScopeWalkerFactory
	}
	return nil
}

// getStableInputRootPathString returns the stable input root path as a
// string. It can be provided to model_command.ExpandStringTemplate(),
// so that the stable input root path is only requested if string
// templates actually reference it.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getStableInputRootPathString() (string, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return "", err
	}
	return mrc.stableInputRootPath.GetUNIXString(), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeAddExternalRepo(repoName path.Component) error {
	if slices.Equal(mrc.subdirectoryComponents, []path.Component{model_starlark.ComponentExternal, repoName}) {
		// Path belongs to the repo that is currently being
		// constructed.
		return nil
	}
	if _, ok := mrc.addedExternalRepos[repoName]; ok {
		// Repo has already been added to the input root.
		return nil
	}
	if _, ok := getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName.String()); ok {
		// Files on repo platforms are only added to the
		// input root on demand by maybeAddRepoPlatformPath().
		return nil
	}

	// Path belongs to an external repo that is different from the
	// repo that is currently being constructed. Merge its source
	// tree into the input root. In addition to the repo itself,
	// this provides any files in other repos that symbolic links
	// contained in the repo may point to.
	mrc.maybeGetDirectoryReaders()
	sourceTree := mrc.environment.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).
		SetPath(repoName.String()))
	if mrc.directoryLoadOptions == nil || !sourceTree.IsSet() {
		return evaluation.ErrMissingDependency
	}
	externalDirectory, err := mrc.inputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
	if err != nil {
		return fmt.Errorf("Failed to create directory %#v: %w", model_starlark.ComponentStrExternal, err)
	}
	if err := externalDirectory.mergeDirectoryMessage(
		newUnmodifiedDirectoryFromContents(model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory())),
		mrc.directoryLoadOptions,
	); err != nil {
		return fmt.Errorf("failed to merge source tree of repo %#v into %#v directory: %w", repoName.String(), model_starlark.ComponentStrExternal, err)
	}
	mrc.addedExternalRepos[repoName] = struct{}{}
	return nil
}

// maybeAddRepoPlatformPath merges the SourceTree of a path on the repo
// platform into the input root, so that symbolic links pointing into
// external/copied_from_repo_platform can be resolved.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) maybeAddRepoPlatformPath(hostPath *path.Builder) error {
	keyPath, err := getRepoPlatformSourceTreeKeyPath(mrc.repoPlatformName, hostPath)
	if err != nil {
		return fmt.Errorf("invalid path %#v on the repo platform: %w", hostPath.GetUNIXString(), err)
	}
	if _, ok := mrc.addedRepoPlatformPaths[keyPath]; ok {
		return nil
	}
	mrc.maybeGetDirectoryReaders()
	sourceTree := mrc.environment.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).
		SetPath(keyPath))
	if mrc.directoryLoadOptions == nil || !sourceTree.IsSet() {
		return evaluation.ErrMissingDependency
	}
	externalDirectory, err := mrc.inputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
	if err != nil {
		return fmt.Errorf("Failed to create directory %#v: %w", model_starlark.ComponentStrExternal, err)
	}
	if err := externalDirectory.mergeDirectoryMessage(
		newUnmodifiedDirectoryFromContents(model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory())),
		mrc.directoryLoadOptions,
	); err != nil {
		return fmt.Errorf("failed to merge source tree of path %#v on the repo platform into %#v directory: %w", hostPath.GetUNIXString(), model_starlark.ComponentStrExternal, err)
	}
	mrc.addedRepoPlatformPaths[keyPath] = struct{}{}
	return nil
}

func createDownloadSuccessResult[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](integrity *model_fetch_pb.SubresourceIntegrityBuilder, sha256 []byte) eval.Value {
	fields := map[string]any{
		"success": eval.Bool(true),
	}

	if integrity == nil {
		integrity = (&model_fetch_pb.SubresourceIntegrityBuilder{}).
			SetHashAlgorithm(model_fetch_pb.SubresourceIntegrity_SHA256).
			SetHash(sha256)
	}
	fields["integrity"] = eval.String(strings.ToLower(integrity.GetHashAlgorithm().String()) + "-" + base64.StdEncoding.EncodeToString(integrity.GetHash()))
	if integrity.GetHashAlgorithm() == model_fetch_pb.SubresourceIntegrity_SHA256 {
		fields["sha256"] = eval.String(hex.EncodeToString(integrity.GetHash()))
	}

	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, fields)
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doDownload(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 8 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 8", b.Name(), len(args.Positional))
	}
	var urls []string
	output := mrc.defaultWorkingDirectoryPath
	sha256 := ""
	executable := false
	allowFail := false
	canonicalID := ""
	var auth map[string]map[string]string
	var headers map[string]string
	integrity := ""
	block := true
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"url", unpack.Bind(&urls, unpack.Or([]unpack.UnpackerInto[[]string]{
			unpack.List(unpack.Stringer(unpack.URL)),
			unpack.Singleton(unpack.Stringer(unpack.URL)),
		})),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"sha256?", unpack.Bind(&sha256, unpack.String),
		"executable?", unpack.Bind(&executable, unpack.Bool),
		"allow_fail?", unpack.Bind(&allowFail, unpack.Bool),
		"canonical_id?", unpack.Bind(&canonicalID, unpack.String),
		"auth?", unpack.Bind(&auth, unpack.Dict(unpack.Stringer(unpack.URL), unpack.Dict(unpack.String, unpack.String))),
		"headers?", unpack.Bind(&headers, unpack.Dict(unpack.String, unpack.String)),
		"integrity?", unpack.Bind(&integrity, unpack.String),
		"block?", unpack.Bind(&block, unpack.Bool),
	); err != nil {
		return nil, err
	}

	integrityMessage, err := parseSubresourceIntegrityOrSHA256(integrity, sha256)
	if err != nil {
		return nil, err
	}

	sortedHeaders := make([]protorecord.Built[model_fetch_pb.Target_HeaderView], 0, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		// The target is part of the key of HttpFileContents,
		// which is stored. Credentials may therefore not be
		// placed in it. The fetcher obtains credentials from
		// the credential service instead.
		if isCredentialHeader(name) {
			continue
		}
		sortedHeaders = append(sortedHeaders, (&model_fetch_pb.Target_HeaderBuilder{}).
			SetName(name).
			SetValue(headers[name]).Build())
	}
	target := (&model_fetch_pb.TargetBuilder{}).
		SetUrls(protorecord.BuildRepeatedString(urls...)).
		SetIntegrity(integrityMessage.Build()).
		SetHeaders(protorecord.BuildRepeatedMessage(sortedHeaders...))
	// Credentials provided through auth are ignored for the same
	// reason as those provided through headers.

	fileContentsValue := mrc.environment.GetHTTPFileContentsValue((&model_analysis_pb.HttpFileContents_KeyBuilder{}).
		SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
			SetTarget(target.Build()).
			SetAllowFail(allowFail).Build()))

	// Depending on whether "block" is set to true or not,
	// immediately attempt to insert the downloaded file into the
	// file system or delay it until result.wait() is called.
	if block {
		return mrc.completeDownload(output, executable, integrityMessage, fileContentsValue)
	}
	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
		"wait": eval.NewBuiltin("repository_ctx.download.wait", func(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
			return mrc.completeDownload(output, executable, integrityMessage, fileContentsValue)
		}),
	}), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) completeDownload(output *model_starlark.BarePath, executable bool, integrity *model_fetch_pb.SubresourceIntegrityBuilder, fileContentsValue model_core.Message[model_analysis_pb.HttpFileContents_ValueView, TReference]) (eval.Value, error) {
	if !fileContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	exists := fileContentsValue.Message.GetExists()
	if !exists.IsSet() {
		// File does not exist, or allow_fail was set and an
		// error occurred.
		return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
			"success": eval.Bool(false),
		}), nil
	}

	// Insert the downloaded file into the file system.
	r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", output.GetUNIXString())
	}

	if err := r.stack.Peek().setFile(
		mrc.directoryLoadOptions,
		*r.TerminalName,
		&changeTrackingFile[TReference, TMetadata]{
			isExecutable: executable,
			contents: unmodifiedFileContents[TReference, TMetadata]{
				contents: model_core.Nested(fileContentsValue, exists.GetContents()),
			},
		},
	); err != nil {
		return nil, err
	}

	return createDownloadSuccessResult[TReference, TMetadata](integrity, exists.GetSha256()), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doDownloadAndExtract(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 9 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 9", b.Name(), len(args.Positional))
	}
	var urls []string
	output := mrc.defaultWorkingDirectoryPath
	sha256 := ""
	typeStr := ""
	var stripPrefix path.Parser = &path.EmptyBuilder
	allowFail := false
	canonicalID := ""
	var auth map[string]map[string]string
	var headers map[string]string
	integrity := ""
	var renameFiles map[string]string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"url", unpack.Bind(&urls, unpack.Or([]unpack.UnpackerInto[[]string]{
			unpack.List(unpack.Stringer(unpack.URL)),
			unpack.Singleton(unpack.Stringer(unpack.URL)),
		})),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"sha256?", unpack.Bind(&sha256, unpack.String),
		"type?", unpack.Bind(&typeStr, unpack.String),
		"strip_prefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
		"allow_fail?", unpack.Bind(&allowFail, unpack.Bool),
		"canonical_id?", unpack.Bind(&canonicalID, unpack.String),
		"auth?", unpack.Bind(&auth, unpack.Dict(unpack.Stringer(unpack.URL), unpack.Dict(unpack.String, unpack.String))),
		"headers?", unpack.Bind(&headers, unpack.Dict(unpack.String, unpack.String)),
		"integrity?", unpack.Bind(&integrity, unpack.String),
		"rename_files?", unpack.Bind(&renameFiles, unpack.Dict(unpack.String, unpack.String)),
		// For compatibility with Bazel < 8.
		"stripPrefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
	); err != nil {
		return nil, err
	}

	integrityMessage, err := parseSubresourceIntegrityOrSHA256(integrity, sha256)
	if err != nil {
		return nil, err
	}
	renamedFiles, err := newArchiveRenamedFiles(renameFiles)
	if err != nil {
		return nil, err
	}

	var typeToMatch string
	if typeStr != "" {
		typeToMatch = "." + typeStr
	} else if len(urls) > 0 {
		typeToMatch = urls[0]
	} else {
		return nil, errors.New("no URLs provided")
	}
	archiveFormat, ok := inferArchiveFormatFromURL(typeToMatch)
	if !ok {
		return nil, fmt.Errorf("cannot derive archive format from file extension of %#v", typeToMatch)
	}

	archiveContentsValue := mrc.environment.GetHTTPArchiveContentsValue((&model_analysis_pb.HttpArchiveContents_KeyBuilder{}).
		SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
			SetTarget((&model_fetch_pb.TargetBuilder{}).
				SetIntegrity(integrityMessage.Build()).
				SetUrls(protorecord.BuildRepeatedString(urls...)).Build()).
			SetAllowFail(allowFail).Build()).
		SetExtractOptions((&model_analysis_pb.ExtractOptionsBuilder{}).
			SetFormat(archiveFormat).
			SetRenameFiles(renamedFiles).
			Build()))
	if !archiveContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	archive := archiveContentsValue.Message.GetExists()
	if !archive.IsSet() {
		// File does not exist, or allow_fail was set and an
		// error occurred.
		return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
			"success": eval.Bool(false),
		}), nil
	}

	// Determine which directory to place inside the file system.
	archiveRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromReference(model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetExists().GetContents())),
	}
	rootDirectoryResolver := changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(&archiveRootDirectory),
	}
	if err := path.Resolve(stripPrefix, path.NewRelativeScopeWalker(&rootDirectoryResolver)); err != nil {
		return nil, errors.New("failed to strip prefix from contents")
	}

	// Insert the directory into the file system.
	r := &changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}

	if err := r.stack.Peek().overlayDirectory(rootDirectoryResolver.stack.Peek(), mrc.directoryLoadOptions); err != nil {
		return nil, fmt.Errorf("failed to extract archive into %#v: %w", output.GetUNIXString(), err)
	}

	return createDownloadSuccessResult[TReference, TMetadata](integrityMessage, archiveContentsValue.Message.GetExists().GetSha256()), nil
}

// bytesToValidString converts a byte slice containing UTF-8 encoded
// characters to a string. If invalid UTF-8 sequences are encountered,
// U+FFFD is emitted.
func bytesToValidString(p []byte) (string, bool) {
	if utf8.Valid(p) {
		// Fast path: byte slice is already valid UTF-8.
		return string(p), true
	}

	// Slow path: byte slice contains one or more invalid sequences.
	var sb strings.Builder
	for {
		r, size := utf8.DecodeRune(p)
		if size == 0 {
			return sb.String(), false
		}
		sb.WriteRune(r)
		p = p[size:]
	}
}

// newCommandEnvironmentVariableList creates the list of environment
// variables of a command that is run as part of a module extension or
// repository rule. It contains the environment variables provided
// through --repo_env, overridden by the ones that are provided
// explicitly. String templates contained in the former are preserved,
// so that they are expanded by the worker.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) newCommandEnvironmentVariableList(environment map[string]string) (model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata], error) {
	var badMessage model_core.PatchedMessage[protorecord.Built[protorecord.RepeatedMessage[model_command_pb.EnvironmentVariableListView]], TMetadata]
	builder := btree.NewBuilder(
		mrc.context,
		newActionBTreeOptions(mrc.actionEncoder, mrc.computer.referenceFormat, mrc.environment),
		btree.Summarizer[model_command_pb.EnvironmentVariableView, model_command_pb.EnvironmentVariableListSummaryView, string](model_command.EnvironmentVariableListSummarizer),
	)
	defer builder.Discard()

	// Merge both lists, which are both sorted by name.
	names := slices.Sorted(maps.Keys(environment))
	pushExplicit := func() error {
		name := names[0]
		names = names[1:]
		return builder.PushLeaf(
			model_core.NewSimplePatchedMessage[TMetadata](
				(&model_command_pb.EnvironmentVariableBuilder{}).
					SetName(name).
					SetValue(model_command.NewPlainStringTemplate(environment[name])).
					Build(),
			),
			name,
		)
	}
	var errIter error
	for repoEnvironmentVariable := range btree.AllLeaves(
		mrc.context,
		mrc.actionReaders.CommandEnvironmentVariableList,
		model_core.Nested(mrc.repoEnvironmentVariablesValue, mrc.repoEnvironmentVariablesValue.Message.GetEnvironmentVariables()),
		&errIter,
	) {
		name := repoEnvironmentVariable.Message.GetName()
		for len(names) > 0 && names[0] < name {
			if err := pushExplicit(); err != nil {
				return badMessage, err
			}
		}
		if len(names) > 0 && names[0] == name {
			// Overridden by an explicitly provided value.
			continue
		}
		if err := builder.PushLeaf(model_core.Patch(mrc.environment, repoEnvironmentVariable), name); err != nil {
			return badMessage, err
		}
	}
	if errIter != nil {
		return badMessage, errIter
	}
	for len(names) > 0 {
		if err := pushExplicit(); err != nil {
			return badMessage, err
		}
	}

	list, err := builder.FinalizeList()
	if err != nil {
		return badMessage, err
	}
	return buildAllPatched(list), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doExecute(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetActionEncoder()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetFileReader()
	execPKIXPublicKey, repoPlatformErr := mrc.getRepoPlatformExecPKIXPublicKey()
	if repoPlatformErr != nil && !errors.Is(repoPlatformErr, evaluation.ErrMissingDependency) {
		return nil, repoPlatformErr
	}
	mrc.maybeGetRepoEnvironmentVariablesValue()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.actionEncoder == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() ||
		!mrc.repoEnvironmentVariablesValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	var arguments []any
	timeout := int64(600)
	environment := map[string]string{}
	quiet := true
	workingDirectory := mrc.defaultWorkingDirectoryPath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"arguments", unpack.Bind(&arguments, unpack.List(
			unpack.Or([]unpack.UnpackerInto[any]{
				unpack.Decay(unpack.String),
				unpack.Decay(mrc.pathUnpackerInto),
			}),
		)),
		"timeout?", unpack.Bind(&timeout, unpack.Int[int64]()),
		"environment?", unpack.Bind(&environment, unpack.Dict(unpack.String, unpack.String)),
		"quiet?", unpack.Bind(&quiet, unpack.Bool),
		"working_directory?", unpack.Bind(&workingDirectory, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}

	// Convert arguments and environment
	// variables to B-trees, so that they can
	// be attached to the Command message.
	referenceFormat := mrc.computer.referenceFormat
	argumentsBuilder := newArgumentsBuilder(mrc.context, mrc.actionEncoder, referenceFormat, mrc.environment)
	for _, argument := range arguments {
		var argumentStr string
		switch typedArgument := argument.(type) {
		case string:
			argumentStr = typedArgument
		case *model_starlark.BarePath:
			argumentStr = typedArgument.GetUNIXString()
		default:
			panic("unexpected argument type")
		}
		if err := argumentsBuilder.PushChild(
			model_core.NewSimplePatchedMessage[TMetadata](newArgumentListLeaf(argumentStr)),
		); err != nil {
			return nil, err
		}
	}
	argumentList, err := argumentsBuilder.FinalizeList()
	if err != nil {
		return nil, err
	}

	environmentVariableList, err := mrc.newCommandEnvironmentVariableList(environment)
	if err != nil {
		return nil, err
	}

	// The working directory should be implicitly created.
	if err := path.Resolve(
		workingDirectory,
		mrc.virtualRootScopeWalkerFactory.New(
			&changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
				loadOptions: mrc.directoryLoadOptions,
				stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
			},
		),
	); err != nil {
		return nil, fmt.Errorf("failed to create working directory: %w", err)
	}

	// The command to execute is permitted to make changes to the
	// contents of the repo. These changes should be carried over to
	// any subsequent command and also become part of the repo's
	// final contents. Construct a pattern for capturing the
	// directory in the input root belonging to the repo.
	outputPathPattern := model_command.NewPathPatternMatchingEverything[TMetadata]()
	for i := len(mrc.subdirectoryComponents); i > 0; i-- {
		outputPathPattern, err = model_command.PrependDirectoryToPathPattern(
			mrc.context,
			newActionBTreeOptions(mrc.actionEncoder, referenceFormat, mrc.environment),
			mrc.subdirectoryComponents[i-1].String(),
			outputPathPattern,
		)
		if err != nil {
			return nil, err
		}
	}

	command, err := buildCommand(
		mrc.context,
		mrc.actionEncoder,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(workingDirectory.GetUNIXString()).
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID).
			SetNeedsWritableInputFiles(true),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		buildAllPatched(argumentList),
		environmentVariableList,
		outputPathPattern,
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionWriters.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionWriters.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(timeout).Build()).Build()), nil
	})
	actionResult := mrc.environment.GetActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract standard output and standard error from the results.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	// If the command failed to launch, standard output and
	// standard error may not have been captured. As Starlark code
	// expects these to be present, treat them as being empty.
	stdout, err := model_command.MaybeReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, 1<<22)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}

	stderr, err := model_command.MaybeReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StderrLogName, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard error: %w", err)
	}

	// The command may have mutated the repo's contents. Extract the
	// repo directory contents from the results and copy it into the
	// input root.
	outputRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(outputs, outputs.Message.GetOutputRoot())),
	}
	inputRepoDirectory := mrc.inputRootDirectory
	outputRepoDirectory := &outputRootDirectory
	for _, component := range mrc.subdirectoryComponents {
		if err := inputRepoDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		if err := outputRepoDirectory.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
			return nil, err
		}
		var ok bool
		inputRepoDirectory, ok = inputRepoDirectory.directories[component]
		if !ok {
			return nil, fmt.Errorf("repo directory no longer exists")
		}
		outputRepoDirectory, ok = outputRepoDirectory.directories[component]
		if !ok {
			return nil, fmt.Errorf("repo directory no longer exists")
		}
	}
	*inputRepoDirectory = *outputRepoDirectory

	stderrStr, _ := bytesToValidString(stderr)
	stdoutStr, _ := bytesToValidString(stdout)
	return model_starlark.NewStructFromDict[TReference, TMetadata](nil, map[string]any{
		"return_code": eval.MakeInt64(int64(actionResult.Message.GetExitCode())),
		"stderr":      eval.String(stderrStr),
		"stdout":      eval.String(stdoutStr),
	}), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doExtract(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.directoryLoadOptions == nil || mrc.fileCreationParameters == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	if len(args.Positional) > 3 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 3", b.Name(), len(args.Positional))
	}
	var archive *model_starlark.BarePath
	output := mrc.defaultWorkingDirectoryPath
	var stripPrefix path.Parser = &path.EmptyBuilder
	var renameFiles map[string]string
	typeStr := ""
	watchArchive := "auto"
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"archive", unpack.Bind(&archive, mrc.pathUnpackerInto),
		"output?", unpack.Bind(&output, mrc.pathUnpackerInto),
		"strip_prefix?", unpack.Bind(&stripPrefix, unpack.PathParser(path.UNIXFormat)),
		"rename_files?", unpack.Bind(&renameFiles, unpack.Dict(unpack.String, unpack.String)),
		"type?", unpack.Bind(&typeStr, unpack.String),
		// Changes to files in the input root are always
		// tracked, so this parameter is a no-op.
		"watch_archive?", unpack.Bind(&watchArchive, unpack.String),
	); err != nil {
		return nil, err
	}

	renamedFiles, err := newArchiveRenamedFiles(renameFiles)
	if err != nil {
		return nil, err
	}

	typeToMatch := archive.GetUNIXString()
	if typeStr != "" {
		typeToMatch = "." + typeStr
	}
	archiveFormat, ok := inferArchiveFormatFromURL(typeToMatch)
	if !ok {
		return nil, fmt.Errorf("cannot derive archive format from file extension of %#v", typeToMatch)
	}

	// Open the archive.
	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(archive, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", archive.GetUNIXString(), err)
	}
	if !r.gotScope {
		return nil, fmt.Errorf("archive %#v is not located in the input root", archive.GetUNIXString())
	}
	archiveFile, err := r.getFile()
	if err != nil {
		return nil, fmt.Errorf("cannot get file %#v: %w", archive.GetUNIXString(), err)
	}
	archiveContents, err := archiveFile.contents.createFileMerkleTree(
		mrc.context,
		&capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
			context:                mrc.context,
			fileCreationParameters: mrc.fileCreationParameters,
			fileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(mrc.environment),
			patchedFiles:           mrc.patchedFiles,
			objectCapturer:         mrc.environment,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of file %#v: %w", archive.GetUNIXString(), err)
	}

	archiveContentsValue := mrc.environment.GetArchiveContentsValue(
		model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_analysis_pb.ArchiveContents_KeyBuilder {
			return (&model_analysis_pb.ArchiveContents_KeyBuilder{}).
				SetArchive(archiveContents.Merge(patcher)).
				SetExtractOptions(
					(&model_analysis_pb.ExtractOptionsBuilder{}).
						SetFormat(archiveFormat).
						SetRenameFiles(renamedFiles).
						Build(),
				)
		}),
	)
	if !archiveContentsValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Apply strip_prefix.
	rootDirectoryResolver := changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack: util.NewNonEmptyStack(&changeTrackingDirectory[TReference, TMetadata]{
			unmodifiedDirectory: newUnmodifiedDirectoryFromReference(model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetContents())),
		}),
	}
	if err := path.Resolve(stripPrefix, path.NewRelativeScopeWalker(&rootDirectoryResolver)); err != nil {
		return nil, fmt.Errorf("failed to strip prefix from contents of %#v: %w", archive.GetUNIXString(), err)
	}

	// Place the contents of the archive in the output directory,
	// leaving any existing files that are not part of the archive
	// in place.
	outputResolver := &changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(output, mrc.virtualRootScopeWalkerFactory.New(outputResolver)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", output.GetUNIXString(), err)
	}
	if err := outputResolver.stack.Peek().overlayDirectory(rootDirectoryResolver.stack.Peek(), mrc.directoryLoadOptions); err != nil {
		return nil, fmt.Errorf("failed to extract %#v into %#v: %w", archive.GetUNIXString(), output.GetUNIXString(), err)
	}
	return eval.None, nil
}

// newArchiveRenamedFiles converts the rename_files argument of
// repository_ctx.download_and_extract() and repository_ctx.extract()
// to a list of renamed files, sorted by the normalized path in the
// archive.
//
// Unlike Bazel, which compares keys against the names of entries
// exactly as stored in the archive, keys are normalized, and so are
// the names they are compared against. Keys that can never refer to
// an entry (absolute paths, paths containing "..") are rejected
// instead of being ignored.
func newArchiveRenamedFiles(renameFiles map[string]string) (protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]], error) {
	originalKeys := make(map[string]string, len(renameFiles))
	for from := range renameFiles {
		normalizedFrom, err := normalizeArchiveEntryName(from)
		if err != nil {
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("invalid rename_files key %#v: %w", from, err)
		}
		if normalizedFrom == "." {
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("rename_files key %#v does not refer to an archive entry", from)
		}
		if otherFrom, ok := originalKeys[normalizedFrom]; ok {
			a, b := min(from, otherFrom), max(from, otherFrom)
			return protorecord.Built[protorecord.RepeatedMessage[model_analysis_pb.ExtractOptions_RenamedFileView]]{}, fmt.Errorf("rename_files keys %#v and %#v refer to the same archive entry", a, b)
		}
		originalKeys[normalizedFrom] = from
	}

	renamedFiles := make([]protorecord.Built[model_analysis_pb.ExtractOptions_RenamedFileView], 0, len(renameFiles))
	for _, normalizedFrom := range slices.Sorted(maps.Keys(originalKeys)) {
		renamedFiles = append(
			renamedFiles,
			(&model_analysis_pb.ExtractOptions_RenamedFileBuilder{}).
				SetFrom(normalizedFrom).
				SetTo(renameFiles[originalKeys[normalizedFrom]]).
				Build(),
		)
	}
	return protorecord.BuildRepeatedMessage(renamedFiles...), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doFile(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	var filePath *model_starlark.BarePath
	var content any = []byte(nil)
	executable := true
	legacyUTF8 := true
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
		"content?", unpack.Bind(&content, unpack.Or([]unpack.UnpackerInto[any]{
			unpack.Decay(model_starlark.NewStoredStringFileContentsUnpackerInto[TReference, TMetadata]()),
			unpack.Decay(unpack.Bytes),
		})),
		"executable?", unpack.Bind(&executable, unpack.Bool),
		// This parameter is a no-op, as is the case for Bazel.
		"legacy_utf8?", unpack.Bind(&legacyUTF8, unpack.Bool),
	); err != nil {
		return nil, err
	}

	r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(filePath, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", filePath.GetUNIXString(), err)
	}
	if r.TerminalName == nil {
		return nil, fmt.Errorf("%#v does not resolve to a file", filePath.GetUNIXString())
	}

	var fileContents changeTrackingFileContents[TReference, TMetadata]
	switch typedContent := content.(type) {
	case model_core.Message[model_filesystem_pb.FileContentsView, TReference]:
		// Large string that is backed by storage. Its Merkle
		// tree is identical to the one that would be created
		// when writing it to a file, so there is no need to
		// read the string.
		fileContents = unmodifiedFileContents[TReference, TMetadata]{
			contents: typedContent,
		}
	case []byte:
		if err := mrc.maybeInitializePatchedFiles(); err != nil {
			return nil, err
		}
		patchedFileOffsetBytes := mrc.patchedFilesWriter.GetOffsetBytes()
		if _, err := mrc.patchedFilesWriter.Write(typedContent); err != nil {
			return nil, fmt.Errorf("failed to write to file at %#v: %w", filePath.GetUNIXString(), err)
		}
		fileContents = patchedFileContents[TReference, TMetadata]{
			offsetBytes: patchedFileOffsetBytes,
			sizeBytes:   mrc.patchedFilesWriter.GetOffsetBytes() - patchedFileOffsetBytes,
		}
	default:
		panic("unexpected argument type")
	}

	if err := r.stack.Peek().setFile(
		mrc.directoryLoadOptions,
		*r.TerminalName,
		&changeTrackingFile[TReference, TMetadata]{
			isExecutable: executable,
			contents:     fileContents,
		},
	); err != nil {
		return nil, err
	}

	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doGetenv(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var name string
	var defaultValue *string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"name", unpack.Bind(&name, unpack.String),
		"default?", unpack.Bind(&defaultValue, unpack.IfNotNone(unpack.Pointer(unpack.String))),
	); err != nil {
		return nil, err
	}

	value, found, err := mrc.getRepoEnvironmentVariable(name)
	if err != nil {
		return nil, err
	}
	if found {
		return eval.String(value), nil
	}
	if defaultValue == nil {
		return eval.None, nil
	}
	return eval.String(*defaultValue), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doPath(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}

	var filePath *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	return model_starlark.NewPath(filePath, mrc), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doRead(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileReader()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil || mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}

	if len(args.Positional) > 1 {
		return nil, fmt.Errorf("%s: got %d positional arguments, want at most 1", b.Name(), len(args.Positional))
	}
	var filePath *model_starlark.BarePath
	var watch string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
		"watch?", unpack.Bind(&watch, unpack.String),
	); err != nil {
		return nil, err
	}

	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(filePath, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", filePath.GetUNIXString(), err)
	}

	if r.gotScope {
		// Path resolves to a location inside the input root.
		// Read the file directly.
		patchedFile, err := r.getFile()
		if err != nil {
			return nil, fmt.Errorf("cannot get file %#v: %w", filePath.GetUNIXString(), err)
		}

		f, err := patchedFile.contents.openRead(mrc.context, mrc.fileReader, mrc.patchedFiles)
		if err != nil {
			return nil, fmt.Errorf("failed to open file %#v: %w", filePath.GetUNIXString(), err)
		}

		// TODO: Limit maximum read size!
		data, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("failed to read file %#v: %w", filePath.GetUNIXString(), err)
		}
		return eval.String(string(data)), nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Invoke "cat" to read the file's
	// contents.
	mrc.maybeGetActionEncoder()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	execPKIXPublicKey, repoPlatformErr := mrc.getRepoPlatformExecPKIXPublicKey()
	if repoPlatformErr != nil && !errors.Is(repoPlatformErr, evaluation.ErrMissingDependency) {
		return nil, repoPlatformErr
	}
	mrc.maybeGetRepoEnvironmentVariablesValue()
	stableInputRootPathError := mrc.maybeGetStableInputRootPath()
	if mrc.actionEncoder == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() ||
		!mrc.repoEnvironmentVariablesValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}
	if stableInputRootPathError != nil {
		return nil, stableInputRootPathError
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoEnvironmentVariablesValue, mrc.repoEnvironmentVariablesValue.Message.GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionEncoder,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory("/").
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata]("cat", filePath.GetUNIXString()),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionWriters.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionWriters.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Execute the command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.SuccessfulActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(300).Build()).Build()), nil
	})
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract standard output.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, 1<<22)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	return eval.String(string(stdout)), nil
}

func (moduleOrRepositoryContext[TReference, TMetadata]) doReportProgress(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	var status string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"status", unpack.Bind(&status, unpack.String),
	); err != nil {
		return nil, err
	}
	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doWatch(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}

	var filePath *model_starlark.BarePath
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"path", unpack.Bind(&filePath, mrc.pathUnpackerInto),
	); err != nil {
		return nil, err
	}
	return eval.None, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) doWhich(thread *eval.Thread, b *eval.Builtin, args eval.Args) (eval.Value, error) {
	execPKIXPublicKey, repoPlatformErr := mrc.getRepoPlatformExecPKIXPublicKey()
	if repoPlatformErr != nil && !errors.Is(repoPlatformErr, evaluation.ErrMissingDependency) {
		// Unlike Bazel, in which a host is always present, a
		// repo platform without workers has no programs.
		var program string
		if err := eval.UnpackArgs(
			thread, b.Name(), args,
			"program", unpack.Bind(&program, unpack.String),
		); err != nil {
			return nil, err
		}
		return eval.None, nil
	}
	mrc.maybeGetActionEncoder()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParametersMessage()
	mrc.maybeGetFileReader()
	mrc.maybeGetRepoEnvironmentVariablesValue()
	if mrc.actionEncoder == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		mrc.fileReader == nil ||
		!mrc.repoPlatform.IsSet() ||
		!mrc.repoEnvironmentVariablesValue.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	var program string
	if err := eval.UnpackArgs(
		thread, b.Name(), args,
		"program", unpack.Bind(&program, unpack.String),
	); err != nil {
		return nil, err
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoEnvironmentVariablesValue, mrc.repoEnvironmentVariablesValue.Message.GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionEncoder,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(path.EmptyBuilder.GetUNIXString()),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata]("sh", "-c", shellquote.Join("command", "-v", "--", program)),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return nil, err
	}
	createdCommand, err := mrc.actionWriters.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return nil, fmt.Errorf("failed to create command: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		// The input root is empty, meaning it is not
		// backed by an object.
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).
				SetMaximumSymlinkEscapementLevels(0).Build()), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionWriters.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return nil, fmt.Errorf("failed to encode action: %w", err)
	}

	// Invoke command.
	actionResultKey, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ActionResult_KeyBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(execPKIXPublicKey).
				SetActionReference(actionReference.Build()).
				SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(60).Build()).Build()), nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create action key: %w", err)
	}
	actionResult := mrc.environment.GetActionResultValue(actionResultKey)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	if actionResult.Message.GetExitCode() != 0 {
		// A non-zero exit code indicates that the utility could
		// not be found.
		//
		// https://pubs.opengroup.org/onlinepubs/9799919799/utilities/command.html
		return eval.None, nil
	}

	// Capture the standard output of "command -v" and trim the
	// trailing newline character that it adds.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}

	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	stdoutStr := strings.TrimSuffix(string(stdout), "\n")
	var resolver model_starlark.PathResolver
	if err := path.Resolve(
		path.UNIXFormat.NewParser(stdoutStr),
		path.NewAbsoluteScopeWalker(&resolver),
	); err != nil {
		return nil, fmt.Errorf("failed to resolve path %#v: %w", stdoutStr, err)
	}
	return model_starlark.NewPath(resolver.CurrentPath, mrc), nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Exists(p *model_starlark.BarePath) (bool, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return false, err
	}
	if mrc.directoryLoadOptions == nil {
		return false, evaluation.ErrMissingDependency
	}

	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(p, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		if errors.Is(err, errDirectoryDoesNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r.gotScope {
		if r.TerminalName == nil {
			// No trailing filename, meaning the path corresponds to
			// the directory that we're in right now.
			return true, nil
		}

		d := r.stack.Peek()
		if err := d.maybeLoadContents(r.loadOptions); err != nil {
			return false, err
		}
		if _, ok := d.directories[*r.TerminalName]; ok {
			return true, nil
		}
		if _, ok := d.files[*r.TerminalName]; ok {
			return true, nil
		}
		if _, ok := d.symlinks[*r.TerminalName]; ok {
			return true, nil
		}
		return false, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Invoke "test -e" to check the file's
	// existence.
	//
	// Unlike Bazel, in which a host is always present, a repo
	// platform without workers has no such locations.
	if hasWorkers, err := mrc.repoPlatformHasWorkers(); err != nil {
		return false, err
	} else if !hasWorkers {
		return false, nil
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"sh", "-c", shellquote.Join("test", "-e", p.GetUNIXString())},
		"/",
	)
	if err != nil {
		return false, err
	}
	actionResult := mrc.environment.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	return actionResult.Message.GetExitCode() == 0, nil
}

// newHostCommandExecuteRequest creates an execution request for
// running a command on the repo platform, using the current input root
// of the module or repository context. This can be used to inspect
// parts of the file system that are not part of the input root (e.g.,
// files provided by the operating system).
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) newHostCommandExecuteRequest(arguments []string, workingDirectory string) (model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata], error) {
	mrc.maybeGetActionEncoder()
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryCreationParametersMessage()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()
	mrc.maybeGetFileCreationParametersMessage()
	execPKIXPublicKey, repoPlatformErr := mrc.getRepoPlatformExecPKIXPublicKey()
	if repoPlatformErr != nil && !errors.Is(repoPlatformErr, evaluation.ErrMissingDependency) {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, repoPlatformErr
	}
	mrc.maybeGetRepoEnvironmentVariablesValue()
	if mrc.actionEncoder == nil ||
		mrc.directoryCreationParameters == nil ||
		!mrc.directoryCreationParametersMessage.IsSet() ||
		mrc.directoryReaders == nil ||
		mrc.fileCreationParameters == nil ||
		!mrc.fileCreationParametersMessage.IsSet() ||
		!mrc.repoPlatform.IsSet() ||
		!mrc.repoEnvironmentVariablesValue.IsSet() {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, evaluation.ErrMissingDependency
	}

	referenceFormat := mrc.computer.referenceFormat
	environmentVariableList := model_core.Patch(mrc.environment, model_core.Nested(mrc.repoEnvironmentVariablesValue, mrc.repoEnvironmentVariablesValue.Message.GetEnvironmentVariables()))

	command, err := buildCommand(
		mrc.context,
		mrc.actionEncoder,
		referenceFormat,
		mrc.environment,
		(&model_command_pb.CommandBuilder{}).
			SetWorkingDirectory(workingDirectory).
			SetStableInputRootPathUuid(repoRuleStableInputRootPathUUID),
		mrc.directoryCreationParametersMessage,
		mrc.fileCreationParametersMessage,
		newPlainArgumentList[TMetadata](arguments...),
		environmentVariableList,
		model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{},
	)
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, err
	}
	createdCommand, err := mrc.actionWriters.CommandCommand.EncodeObject(model_core.BuildPatched(command))
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create command: %w", err)
	}

	inputRootReference, err := mrc.computer.createMerkleTreeFromChangeTrackingDirectory(mrc.context, mrc.environment, mrc.inputRootDirectory, mrc.directoryCreationParameters, mrc.directoryReaders, mrc.fileCreationParameters, mrc.patchedFiles)
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create Merkle tree of root directory: %w", err)
	}

	action, err := model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_command_pb.ActionBuilder, error) {
		capturedCommand, err := createdCommand.Value.Capture(mrc.context, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(patcher.AddDecodableReference(model_core.CopyDecodable(createdCommand, capturedCommand)).Build()).
			SetInputRootReference(inputRootReference.Merge(patcher)), nil
	})
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to create action: %w", err)
	}
	createdAction, err := mrc.actionWriters.CommandAction.EncodeObject(model_core.BuildPatched(action))
	if err != nil {
		return model_core.PatchedMessage[*model_analysis_pb.ExecuteRequestBuilder, TMetadata]{}, fmt.Errorf("failed to encode action: %w", err)
	}

	return model_core.BuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) (*model_analysis_pb.ExecuteRequestBuilder, error) {
		actionReference, err := patcher.CaptureAndAddDecodableReference(mrc.context, createdAction, mrc.environment)
		if err != nil {
			return nil, err
		}
		return (&model_analysis_pb.ExecuteRequestBuilder{}).
			SetPlatformPkixPublicKey(execPKIXPublicKey).
			SetActionReference(actionReference.Build()).
			SetExecutionTimeout((&wellknown.DurationBuilder{}).SetSeconds(300).Build()), nil
	})
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) IsDir(p *model_starlark.BarePath) (bool, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return false, err
	}
	if mrc.directoryLoadOptions == nil {
		return false, evaluation.ErrMissingDependency
	}

	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(p, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		if errors.Is(err, errDirectoryDoesNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r.gotScope {
		if r.TerminalName == nil {
			// No trailing filename, meaning the path corresponds to
			// the directory that we're in right now.
			return true, nil
		}

		d := r.stack.Peek()
		if err := d.maybeLoadContents(r.loadOptions); err != nil {
			return false, err
		}
		if _, ok := d.directories[*r.TerminalName]; ok {
			return true, nil
		}
		if _, ok := d.symlinks[*r.TerminalName]; ok {
			// TODO: Add support for following symbolic links
			// contained in the input root.
			return false, fmt.Errorf("path.is_dir(%#v) for symbolic links in the input root has not been implemented yet", p.GetUNIXString())
		}
		return false, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a directory provided by the operating system or
	// stored in the home directory). Invoke "test -d" to check
	// whether it is a directory.
	//
	// Unlike Bazel, in which a host is always present, a repo
	// platform without workers has no such locations.
	if hasWorkers, err := mrc.repoPlatformHasWorkers(); err != nil {
		return false, err
	} else if !hasWorkers {
		return false, nil
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"sh", "-c", shellquote.Join("test", "-d", p.GetUNIXString())},
		"/",
	)
	if err != nil {
		return false, err
	}
	actionResult := mrc.environment.GetActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.ActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return false, evaluation.ErrMissingDependency
	}
	return actionResult.Message.GetExitCode() == 0, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Readdir(p *model_starlark.BarePath) ([]path.Component, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	r := &changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(p, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		if errors.Is(err, errDirectoryDoesNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r.gotScope {
		infos, err := r.stack.Peek().readDir(r.loadOptions)
		if err != nil {
			return nil, err
		}
		names := make([]path.Component, len(infos))
		for i, info := range infos {
			names[i] = info.Name()
		}
		return names, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a directory provided by the operating system or
	// stored in the home directory). Invoke "ls -A" to obtain a
	// directory listing.
	//
	// Ideally we'd run "find . -depth 1 -print0", but that does not
	// return paths in sorted order. Sorting on our end leads to
	// unnecessary cache invalidation.
	mrc.maybeGetFileReader()
	if mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"ls", "-A"},
		p.GetUNIXString(),
	)
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Extract filenames from the output of "ls".
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	var filenames []path.Component
	for filenameBytes := range bytes.SplitSeq(bytes.TrimSuffix(stdout, []byte{'\n'}), []byte{'\n'}) {
		filenameStr, valid := bytesToValidString(filenameBytes)
		if !valid {
			return nil, fmt.Errorf("invalid UTF-8 character sequences in filename %#v", filenameStr)
		}
		filename, ok := path.NewComponent(filenameStr)
		if !ok {
			return nil, fmt.Errorf("invalid filename %#v", filenameStr)
		}
		filenames = append(filenames, filename)
	}
	return filenames, nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) Realpath(p *model_starlark.BarePath) (*model_starlark.BarePath, error) {
	mrc.maybeGetDirectoryReaders()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return nil, err
	}
	if mrc.directoryLoadOptions == nil {
		return nil, evaluation.ErrMissingDependency
	}

	r := &changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]{
		loadOptions: mrc.directoryLoadOptions,
		stack:       util.NewNonEmptyStack(mrc.inputRootDirectory),
	}
	if err := path.Resolve(p, mrc.virtualRootScopeWalkerFactory.New(r)); err != nil {
		return nil, fmt.Errorf("cannot resolve %#v: %w", p.GetUNIXString(), err)
	}
	if r.gotScope {
		// Path resolves to a location inside the input root. As
		// resolution above did not traverse any symbolic links,
		// the path is already canonical, unless the final
		// component is a symbolic link.
		//
		// TODO: Add support for following symbolic links
		// contained in the input root.
		if r.TerminalName != nil {
			if _, ok := r.stack.Peek().symlinks[*r.TerminalName]; ok {
				return nil, fmt.Errorf("path.realpath(%#v) for symbolic links in the input root has not been implemented yet", p.GetUNIXString())
			}
		}
		return p, nil
	}

	// Path resolves to a location that is not part of the input
	// root (e.g., a file provided by the operating system or stored
	// in the home directory). Invoke "realpath" to resolve it.
	mrc.maybeGetFileReader()
	if mrc.fileReader == nil {
		return nil, evaluation.ErrMissingDependency
	}
	executeRequest, err := mrc.newHostCommandExecuteRequest(
		[]string{"realpath", "--", p.GetUNIXString()},
		path.EmptyBuilder.GetUNIXString(),
	)
	if err != nil {
		return nil, err
	}
	actionResult := mrc.environment.GetSuccessfulActionResultValue(
		model_core.NewPatchedMessage(
			(&model_analysis_pb.SuccessfulActionResult_KeyBuilder{}).
				SetExecuteRequest(executeRequest.Message.Build()),
			executeRequest.Patcher,
		),
	)
	if !actionResult.IsSet() {
		return nil, evaluation.ErrMissingDependency
	}

	// Capture the standard output of "realpath" and trim the
	// trailing newline character that it adds.
	outputs, err := model_parser.MaybeDereference(mrc.context, mrc.directoryReaders.CommandOutputs, model_core.Nested(actionResult, actionResult.Message.GetOutputsReference()))
	if err != nil {
		return nil, fmt.Errorf("failed to obtain outputs from action result: %w", err)
	}
	stdout, err := model_command.ReadLogByName(mrc.context, mrc.fileReader, outputs, model_command.StdoutLogName, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("failed to read standard output: %w", err)
	}
	stdoutStr := strings.TrimSuffix(string(stdout), "\n")
	var resolver model_starlark.PathResolver
	if err := path.Resolve(
		path.UNIXFormat.NewParser(stdoutStr),
		path.NewAbsoluteScopeWalker(&resolver),
	); err != nil {
		return nil, fmt.Errorf("failed to resolve path %#v: %w", stdoutStr, err)
	}
	return resolver.CurrentPath, nil
}

// externalRepoAddingPathUnpackerInto is a decorator for
// UnpackerInto[*model_starlark.BarePath] that checks whether paths
// refer to ones belonging to external repositories. If they do, it
// ensures that the repo belonging to that path is added to the input
// root.
type externalRepoAddingPathUnpackerInto[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	context *moduleOrRepositoryContext[TReference, TMetadata]
	base    unpack.UnpackerInto[*model_starlark.BarePath]
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) maybeAddExternalRepo(bp *model_starlark.BarePath) error {
	mrc := ui.context
	if components := bp.GetRelativeTo(mrc.externalPath); len(components) >= 1 {
		return mrc.maybeAddExternalRepo(components[0])
	}
	return nil
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) UnpackInto(thread *eval.Thread, v eval.Value, dst **model_starlark.BarePath) error {
	if err := ui.base.UnpackInto(thread, v, dst); err != nil {
		return err
	}
	return ui.maybeAddExternalRepo(*dst)
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) Canonicalize(thread *eval.Thread, v eval.Value) (eval.Value, error) {
	var bp *model_starlark.BarePath
	if err := ui.UnpackInto(thread, v, &bp); err != nil {
		return nil, err
	}
	if err := ui.maybeAddExternalRepo(bp); err != nil {
		return nil, err
	}
	return eval.String(bp.GetUNIXString()), nil
}

func (ui *externalRepoAddingPathUnpackerInto[TReference, TMetadata]) GetConcatenationOperator() syntax.Token {
	return ui.base.GetConcatenationOperator()
}

// relativizeSymlinks is a post-processing pass that can be applied
// against the repo contents to eliminate any symbolic links that have
// absolute targets, or are relative and for which we can't trivially
// determine they don't escape the repo.
//
// Symbolic links pointing to locations inside the stable input root
// are rewritten to relative paths. Symbolic links pointing to locations
// outside the stable input root refer to files on the repo platform.
// These are rewritten to point into copied_from_repo_platform, and the
// corresponding SourceTree is merged into the input root, so that the
// files can be copied into the repo's SourceTree.
//
// This post-processing is necessary to ensure that symbolic links can
// be expanded without depending on the stable input root path, or
// files stored on the host file system of the repo platform workers.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) relativizeSymlinks(maximumEscapementLevels uint32) error {
	mrc.maybeGetDirectoryCreationParameters()
	if err := mrc.maybeGetStableInputRootPath(); err != nil {
		return err
	}
	if mrc.directoryLoadOptions == nil {
		return evaluation.ErrMissingDependency
	}

	// Resolve symlink targets within the input root. Absolute
	// paths are resolved relative to the input root if they reside
	// below the stable input root path. Symlinks are not resolved
	// any further than needed: if the target of a symlink is
	// another symlink, it is left pointing to that symlink.
	r := newChangeTrackingDirectoryResolver(mrc.directoryLoadOptions, mrc.inputRootDirectory)
	r.allowAbsolutePaths = true
	r.noFollowTerminal = true
	var dPath *path.Trace
	for _, component := range mrc.subdirectoryComponents {
		d, ok := r.getCurrentDirectory().directories[component]
		if !ok {
			return nil
		}
		r.pushDirectory(component, d)
		dPath = dPath.Append(component)
	}

	// Capture all files on the repo platform in parallel, by only
	// reporting missing dependencies at the very end.
	missingDependencies := false
	if err := mrc.relativizeSymlinksRecursively(r, dPath, maximumEscapementLevels, &missingDependencies); err != nil {
		return err
	}
	if missingDependencies {
		return evaluation.ErrMissingDependency
	}
	return nil
}

func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) relativizeSymlinksRecursively(r *symlinkFollowingResolver[*changeTrackingDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], dPath *path.Trace, maximumEscapementLevels uint32, missingDependencies *bool) error {
	d := r.getCurrentDirectory()
	if d.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		// This directory is guaranteed to not contain any symlinks
		// that escape beyond the maximum number of permitted levels.
		// There is no need to traverse it.
		return nil
	}

	if err := d.maybeLoadContents(mrc.directoryLoadOptions); err != nil {
		return err
	}
	for name, target := range d.symlinks {
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		if err := path.Resolve(target, escapementCounter); err != nil {
			return fmt.Errorf("failed to resolve symlink %#v %w", name.String(), err)
		}
		if levels := escapementCounter.GetLevels(); levels != nil && *levels <= maximumEscapementLevels {
			continue
		}

		// Target of this symlink is absolute or has too many ".."
		// components.
		rTarget := r.clone()
		normalizedPath, scopeWalker := path.EmptyBuilder.Join(mrc.virtualRootScopeWalkerFactory.New(rTarget))
		if err := path.Resolve(target, path.NewLoopDetectingScopeWalker(scopeWalker)); err != nil {
			return fmt.Errorf("failed to resolve symlink %#v: %w", dPath.Append(name).GetUNIXString(), err)
		}
		if rTarget.isInRoot() {
			// Symlink points to a file that resides inside
			// the input root. Rewrite the target to be of
			// shape "../../a/b/c".
			newTarget := rTarget.getRealPath().RelativeToReversible(dPath.ToForwardPath())
			if newTarget.GetUp() > int(maximumEscapementLevels) {
				return fmt.Errorf("symlink %#v resolves to a path outside the repo", dPath.Append(name).GetUNIXString())
			}
			d.symlinks[name] = newTarget
		} else {
			// Symlink points to a file that resides outside
			// the input root, meaning it refers to a file
			// that is part of the installation of the repo
			// platform worker. Let the symlink point into
			// copied_from_repo_platform, and ensure that the
			// files it refers to are captured.
			//
			// The path may contain ".." components, as
			// path.Builder can't remove them without knowing
			// whether the preceding components are symbolic
			// links. These are resolved physically later on.
			if normalizedPath.GetUNIXString() == "/" {
				return fmt.Errorf("symlink %#v points to the root directory of the repo platform", dPath.Append(name).GetUNIXString())
			}
			if hasWorkers, err := mrc.repoPlatformHasWorkers(); err != nil {
				*missingDependencies = true
			} else if !hasWorkers {
				_, err := mrc.getRepoPlatformExecPKIXPublicKey()
				return fmt.Errorf("symlink %#v with target %#v: %w", dPath.Append(name).GetUNIXString(), normalizedPath.GetUNIXString(), err)
			} else if err := mrc.maybeAddRepoPlatformPath(normalizedPath); err != nil {
				if !errors.Is(err, evaluation.ErrMissingDependency) {
					return err
				}
				*missingDependencies = true
			}

			// Rewrite the target of the symlink to be of
			// shape "../../external/copied_from_repo_platform/a/b/c",
			// relative to the directory containing the
			// symlink.
			newTarget, err := getRelativeSymlinkTarget(
				getCopiedFromRepoPlatformDirectoryPath(mrc.repoPlatformName),
				path.NewForceRelativeParser(normalizedPath),
				dPath.ToForwardPath(),
			)
			if err != nil {
				return err
			}

			// The host path may contain ".." components,
			// which are resolved within
			// copied_from_repo_platform. Only consider
			// leading ".." components to determine whether
			// the symlink escapes the repo.
			escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
			if err := path.Resolve(newTarget, escapementCounter); err != nil {
				return err
			}
			if escapementCounter.GetLeadingLevels() > maximumEscapementLevels {
				return fmt.Errorf("symlink %#v resolves to a path outside the repo", dPath.Append(name).GetUNIXString())
			}
			d.symlinks[name] = newTarget
		}
	}

	for name, dChild := range d.directories {
		r.pushDirectory(name, dChild)
		err := mrc.relativizeSymlinksRecursively(r, dPath.Append(name), maximumEscapementLevels+1, missingDependencies)
		r.popDirectory()
		if err != nil {
			return err
		}
	}
	return nil
}

// isCredentialHeader returns true if an HTTP header provided to
// download() carries credentials. Such headers are not sent, as they
// would otherwise end up in keys that are stored. The fetcher obtains
// credentials from the credential service instead.
func isCredentialHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Cookie", "Proxy-Authorization":
		return true
	default:
		return false
	}
}
