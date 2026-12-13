package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"

	"bonanza.build/pkg/dotbazel"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

func (c *baseComputer[TReference, TMetadata]) ComputeSourceTreeValue(ctx context.Context, key model_analysis_pb.SourceTree_KeyView, e SourceTreeEnvironment[TReference, TMetadata]) (PatchedSourceTreeValue[TMetadata], error) {
	keyPath := key.GetPath()
	repoName, repoRelativePath, isNested := strings.Cut(keyPath, "/")
	if repoPlatformName, ok := getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName); ok {
		// Path on a repo platform. As these are not
		// contained in a repo that can be fetched, it is not
		// possible to compute these by narrowing the value of
		// the parent directory.
		if !isNested {
			return PatchedSourceTreeValue[TMetadata]{}, errors.New("the root directory of the repo platform cannot be captured")
		}
		if err := validateRepoPlatformSourceTreePath(repoRelativePath); err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, err
		}
		return c.captureRepoPlatformSourceTree(ctx, keyPath, repoPlatformName, repoName, repoRelativePath, e)
	}

	canonicalRepo, err := label.NewCanonicalRepo(repoName)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid canonical repo: %w", err)
	}
	if !isNested {
		return c.fetchCanonicalRepo(ctx, canonicalRepo, e)
	}

	// Path inside a repo. Validate the path, and compute it by
	// narrowing the value of the parent directory.
	if err := validateSourceTreePath(repoRelativePath); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	return c.narrowSourceTree(ctx, keyPath, keyPath[:strings.LastIndexByte(keyPath, '/')], e)
}

// copiedFromRepoPlatformName is the name of the fictive repo
// containing files that are copied from the default repo platform,
// using the same pathname layout as the repo platform itself. Canonical
// names of repos always contain a "+", meaning that this name cannot
// collide with any repo, and that it cannot be reached through labels.
//
// Files that are copied from any other repo platform are placed in a
// fictive repo of their own, whose name has the name of the repo
// platform appended to it (e.g., "copied_from_repo_platform.macos").
// As names of repo platforms can't contain a "+" either, the same
// holds for these.
const copiedFromRepoPlatformName = "copied_from_repo_platform"

// getCopiedFromRepoPlatformComponent returns the name of the fictive
// repo containing files that are copied from a given repo platform.
func getCopiedFromRepoPlatformComponent(repoPlatformName string) path.Component {
	if repoPlatformName == defaultRepoPlatformName {
		return path.MustNewComponent(copiedFromRepoPlatformName)
	}
	return path.MustNewComponent(copiedFromRepoPlatformName + "." + repoPlatformName)
}

// getRepoPlatformNameFromCopiedFromRepoPlatformName is the inverse of
// getCopiedFromRepoPlatformComponent(). It returns false if the name
// is the one of an actual repo.
func getRepoPlatformNameFromCopiedFromRepoPlatformName(repoName string) (string, bool) {
	if repoName == copiedFromRepoPlatformName {
		return defaultRepoPlatformName, true
	}
	repoPlatformName, ok := strings.CutPrefix(repoName, copiedFromRepoPlatformName+".")
	if !ok || repoPlatformName == defaultRepoPlatformName {
		return "", false
	}
	return repoPlatformName, true
}

// getRepoPlatformSourceTreeKeyPath returns the path to set in the key
// of SourceTree to capture an absolute path on a repo platform. The
// path may contain ".." components, as these are resolved physically
// while capturing.
func getRepoPlatformSourceTreeKeyPath(repoPlatformName string, hostPath *path.Builder) (string, error) {
	keyPath, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(path.NewForwardPath(getCopiedFromRepoPlatformComponent(repoPlatformName)), scopeWalker); err != nil {
		return "", err
	}
	keyPath, scopeWalker = keyPath.Join(path.VoidScopeWalker)
	if err := path.Resolve(path.NewForceRelativeParser(hostPath), scopeWalker); err != nil {
		return "", err
	}
	return keyPath.StripTrailingSlash().GetUNIXString(), nil
}

// getRepoPlatformAbsolutePath converts a path that is relative to the
// root directory of the repo platform to an absolute path, as used by
// the key of RepoPlatformHostPath. The path may contain ".."
// components.
func getRepoPlatformAbsolutePath(hostPath path.Parser) (string, error) {
	absolutePath, scopeWalker := path.RootBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(hostPath, scopeWalker); err != nil {
		return "", err
	}
	return absolutePath.GetUNIXString(), nil
}

// getCopiedFromRepoPlatformDirectoryPath returns the path of the
// directory in the input root at which files copied from a repo
// platform are placed.
func getCopiedFromRepoPlatformDirectoryPath(repoPlatformName string) path.ForwardPath {
	return path.NewForwardPath(model_starlark.ComponentExternal, getCopiedFromRepoPlatformComponent(repoPlatformName))
}

// validateSourceTreePath validates that a path relative to the root
// of a repo only consists of valid pathname components.
func validateSourceTreePath(repoRelativePath string) error {
	for _, component := range strings.Split(repoRelativePath, "/") {
		if _, ok := path.NewComponent(component); !ok {
			return fmt.Errorf("invalid path component %#v", component)
		}
	}
	return nil
}

// validateRepoPlatformSourceTreePath validates a path relative to the
// root directory of the repo platform. Unlike paths inside repos,
// these may contain ".." components. As any of the preceding
// components may be a symbolic link, these cannot be removed without
// capturing the path. ".." components are resolved physically, both
// when capturing the path on the repo platform and when resolving it
// within the captured files.
//
// Paths are not permitted to go above the root directory, as
// resolving "/.." yields "/" on the repo platform, while doing so
// within the captured files would escape copied_from_repo_platform.
// path.Builder already removes leading ".." components of absolute
// paths, meaning that this only rejects paths that are unlikely to
// occur in practice (e.g., "a/../..").
func validateRepoPlatformSourceTreePath(hostPath string) error {
	depth := 0
	for _, component := range strings.Split(hostPath, "/") {
		if component == ".." {
			if depth == 0 {
				return fmt.Errorf("path %#v resolves to a location above the root directory of the repo platform", "/"+hostPath)
			}
			depth--
		} else if _, ok := path.NewComponent(component); ok {
			depth++
		} else {
			return fmt.Errorf("invalid path component %#v", component)
		}
	}
	return nil
}

// narrowSourceTree computes the SourceTree value of a path inside a
// repo, by extracting the path from the SourceTree value of its
// parent. As the value of the parent contains everything needed to
// resolve the parent's path and is closed, no other values need to be
// requested.
func (c *baseComputer[TReference, TMetadata]) narrowSourceTree(ctx context.Context, keyPath, parentPath string, e SourceTreeEnvironment[TReference, TMetadata]) (PatchedSourceTreeValue[TMetadata], error) {
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	parentSourceTree := e.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(parentPath))
	if !gotDirectoryCreationParameters || !gotDirectoryReaders || !parentSourceTree.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}
	reposRootDirectory, err := copySourceTreePath(
		&changeTrackingDirectory[TReference, TMetadata]{
			unmodifiedDirectory: newUnmodifiedDirectoryFromContents(
				model_core.Nested(parentSourceTree, parentSourceTree.Message.GetRootDirectory()),
			),
		},
		loadOptions,
		keyPath,
	)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	return c.returnSourceTree(
		ctx,
		e,
		reposRootDirectory,
		directoryCreationParameters,
		directoryReaders,
		/* fileCreationParameters = */ nil,
		/* patchedFiles = */ nil,
	)
}

// copySourceTreePath copies a path out of a closed repos root
// directory into a new one, together with any symbolic links that need
// to be followed to resolve it, and anything that symbolic links
// contained in it can reach.
//
// If the path cannot be resolved, because it refers to a symbolic link
// whose target does not exist, everything up to the point where
// resolution of the target failed is kept, so that resolution fails in
// the same way. If the path does not exist, an empty directory is
// returned.
func copySourceTreePath[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	sourceRootDirectory *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	keyPath string,
) (*changeTrackingDirectory[TReference, TMetadata], error) {
	copier := newFileAndDependenciesCopier[TReference, TMetadata](loadOptions)
	copier.allowDanglingSymlinks = true
	reposRootDirectory := &changeTrackingDirectory[TReference, TMetadata]{}
	if err := copier.copyFileAndDependencies(
		copier.newResolver(sourceRootDirectory, reposRootDirectory),
		path.UNIXFormat.NewParser(keyPath),
		/* fileType = */ nil,
	); err != nil {
		if !isDanglingSymlinkError(err) {
			return nil, err
		}
		lastSlash := strings.LastIndexByte(keyPath, '/')
		name, ok := path.NewComponent(keyPath[lastSlash+1:])
		if !ok {
			// Path ends with "..", meaning it does not
			// refer to a symbolic link.
			return &changeTrackingDirectory[TReference, TMetadata]{}, nil
		}
		isSymlink, err := changeTrackingDirectoryChildIsSymlink(
			sourceRootDirectory,
			loadOptions,
			keyPath[:lastSlash],
			name,
		)
		if err != nil {
			return nil, err
		}
		if !isSymlink {
			return &changeTrackingDirectory[TReference, TMetadata]{}, nil
		}
	}
	return reposRootDirectory, nil
}

// captureRepoPlatformSourceTree computes the SourceTree value of a
// path on the repo platform. RepoPlatformHostPath is requested for the
// path itself, and for all symbolic links contained in the captured
// directories that point to locations outside of them, until the
// closure of the path is obtained. Paths that have already been
// requested are tracked, so that cycles of symbolic links on the repo
// platform terminate.
//
// SourceTree is deliberately not requested for these symbolic links,
// as cycles of symbolic links would then turn into cycles in the
// evaluation graph.
func (c *baseComputer[TReference, TMetadata]) captureRepoPlatformSourceTree(ctx context.Context, keyPath, repoPlatformName, capturedRepoName, hostPath string, e SourceTreeEnvironment[TReference, TMetadata]) (PatchedSourceTreeValue[TMetadata], error) {
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	if !gotDirectoryCreationParameters || !gotDirectoryReaders {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}

	absoluteHostPath, err := getRepoPlatformAbsolutePath(path.UNIXFormat.NewParser(hostPath))
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid path on the repo platform: %w", err)
	}
	var capturedRootDirectory changeTrackingDirectory[TReference, TMetadata]
	pendingPaths := []string{absoluteHostPath}
	requestedPaths := map[string]struct{}{pendingPaths[0]: {}}
	for len(pendingPaths) > 0 {
		// Request all pending paths before reporting missing
		// dependencies, so that they are captured in parallel.
		currentPaths := pendingPaths
		pendingPaths = nil
		missingDependencies := false
		for _, currentPath := range currentPaths {
			hostPathValue := e.GetRepoPlatformHostPathValue((&model_analysis_pb.RepoPlatformHostPath_KeyBuilder{}).
				SetRepoPlatformName(repoPlatformName).
				SetAbsolutePath(currentPath))
			if !hostPathValue.IsSet() {
				missingDependencies = true
				continue
			}
			if err := capturedRootDirectory.mergeDirectoryMessage(
				newUnmodifiedDirectoryFromContents(model_core.Nested(hostPathValue, hostPathValue.Message.GetRootDirectory())),
				loadOptions,
			); err != nil {
				return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to merge captured path %#v: %w", currentPath, err)
			}
			uncapturedSymlinkPaths, err := findRepoPlatformSymlinksLeavingPath(&capturedRootDirectory, loadOptions, currentPath)
			if err != nil {
				return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to find symbolic links in captured path %#v: %w", currentPath, err)
			}
			for _, uncapturedSymlinkPath := range uncapturedSymlinkPaths {
				if _, ok := requestedPaths[uncapturedSymlinkPath]; !ok {
					requestedPaths[uncapturedSymlinkPath] = struct{}{}
					pendingPaths = append(pendingPaths, uncapturedSymlinkPath)
				}
			}
		}
		if missingDependencies {
			return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
	}

	// Targets of symbolic links captured by RepoPlatformHostPath
	// only have leading ".." components that don't go above the
	// root directory, unless they contain ".." components following
	// other components. Searching the root directory for symbolic
	// links leaving it thus yields the latter.
	var unboundedSymlinkPaths []string
	if err := findUncapturedRepoPlatformSymlinks(&capturedRootDirectory, loadOptions, path.ForwardPath{}, 0, &unboundedSymlinkPaths); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	for _, unboundedSymlinkPath := range unboundedSymlinkPaths {
		requestedPaths[unboundedSymlinkPath] = struct{}{}
	}
	if err := containRepoPlatformSymlinks(&capturedRootDirectory, loadOptions, requestedPaths); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}

	// Copy the requested path out of everything that was captured.
	reposRootDirectory, err := copySourceTreePath(
		&changeTrackingDirectory[TReference, TMetadata]{
			directories: map[path.Component]*changeTrackingDirectory[TReference, TMetadata]{
				path.MustNewComponent(capturedRepoName): &capturedRootDirectory,
			},
		},
		loadOptions,
		keyPath,
	)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	return c.returnSourceTree(
		ctx,
		e,
		reposRootDirectory,
		directoryCreationParameters,
		directoryReaders,
		/* fileCreationParameters = */ nil,
		/* patchedFiles = */ nil,
	)
}

// containRepoPlatformSymlinks rewrites the targets of symbolic links
// captured from the repo platform whose targets may point to locations
// outside the directory that was captured, including those that
// contain ".." components following other components (e.g.,
// "a/../../b"). On the repo platform such paths may resolve to the
// root directory, as "/.." resolves to "/". Within the repos root
// directory they would resolve to locations outside of
// copied_from_repo_platform.
//
// Symbolic links are resolved within the closure of everything that was
// captured, and their targets are replaced with the relative path of
// the location they resolve to. This ensures that targets only contain
// leading ".." components, meaning copied_from_repo_platform has a
// maximum symlink escapement level of zero. The final component of the
// target is not followed, so that chains of symbolic links are
// preserved.
//
// If the target does not exist, the symbolic link is made to point to
// itself. This ensures that it doesn't start to resolve if additional
// files are merged into the root directory later on.
func containRepoPlatformSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	symlinkPaths map[string]struct{},
) error {
	// Process symbolic links in a deterministic order, as
	// rewriting may affect the resolution of other symbolic links.
	for _, symlinkPath := range slices.Sorted(maps.Keys(symlinkPaths)) {
		// Symbolic links are captured at their real locations,
		// meaning their parent directories can be looked up
		// without following symbolic links. The requested path
		// may contain ".." components following symbolic links,
		// meaning it is not the real location of any symbolic
		// link.
		parsedSymlinkPath, err := parseForwardPath(symlinkPath, path.NewAbsoluteScopeWalker)
		if err != nil {
			continue
		}
		components := parsedSymlinkPath.ToList()
		if len(components) == 0 {
			// Path refers to the root directory, meaning
			// it cannot be the location of a symbolic link.
			continue
		}
		directoryPath := path.NewForwardPath(components[:len(components)-1]...)
		name := components[len(components)-1]

		r := newChangeTrackingDirectoryResolver(loadOptions, rootDirectory)
		r.clampAboveRoot = true
		r.noFollowTerminal = true
		d := rootDirectory
		for _, component := range directoryPath.ToList() {
			var ok bool
			if err := d.maybeLoadContents(loadOptions); err != nil {
				return err
			}
			if d, ok = d.directories[component]; !ok {
				break
			}
			r.pushDirectory(component, d)
		}
		if d == nil {
			// Path was captured, but does not refer to a
			// symbolic link.
			continue
		}
		if err := d.maybeLoadContents(loadOptions); err != nil {
			return err
		}
		target, ok := d.symlinks[name]
		if !ok {
			continue
		}

		exists := false
		if err := r.resolve(target); err == nil {
			if exists, err = r.terminalExists(); err != nil {
				return fmt.Errorf("failed to resolve symbolic link %#v: %w", symlinkPath, err)
			}
		} else if !isDanglingSymlinkError(err) {
			return fmt.Errorf("failed to resolve symbolic link %#v: %w", symlinkPath, err)
		}
		if !exists {
			d.symlinks[name] = path.UNIXFormat.NewParser(name.String())
			continue
		}

		// Make the target relative to the directory containing
		// the symbolic link.
		d.symlinks[name] = r.getRealPath().RelativeToReversible(directoryPath)
	}
	return nil
}

// findRepoPlatformSymlinksLeavingPath resolves a path on the repo
// platform within the directory hierarchy captured from it. If it
// resolves to a directory, the absolute paths of symbolic links
// contained in it whose targets may lie outside of it are returned.
// These need to be captured separately to obtain the closure of the
// path.
//
// Resolution is performed within the captured directory hierarchy, as
// opposed to having RepoPlatformHostPath report these paths. This
// allows them to be found by inspecting the maximum symlink escapement
// levels of the captured directories, without needing to store an
// unbounded list of paths.
func findRepoPlatformSymlinksLeavingPath[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	hostPath string,
) ([]string, error) {
	r := newChangeTrackingDirectoryResolver(loadOptions, rootDirectory)
	r.clampAboveRoot = true
	if err := path.Resolve(path.UNIXFormat.NewParser(hostPath), path.NewLoopDetectingScopeWalker(path.NewAbsoluteScopeWalker(r))); err != nil {
		if isDanglingSymlinkError(err) {
			// Path does not exist on the repo platform.
			return nil, nil
		}
		return nil, err
	}
	if _, ok := r.getFile(); ok {
		return nil, nil
	}
	var symlinkPaths []string
	if err := findUncapturedRepoPlatformSymlinks(r.getCurrentDirectory(), loadOptions, r.getRealPath().StripTrailingSlash(), 0, &symlinkPaths); err != nil {
		return nil, err
	}
	// Request paths in a deterministic order.
	slices.Sort(symlinkPaths)
	return symlinkPaths, nil
}

// findUncapturedRepoPlatformSymlinks traverses a directory that was
// captured by RepoPlatformHostPath, and returns the absolute paths of
// all symbolic links contained in it whose targets may lie outside
// the directory.
func findUncapturedRepoPlatformSymlinks[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	d *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	dPath path.ForwardPath,
	maximumEscapementLevels uint32,
	uncapturedSymlinkPaths *[]string,
) error {
	if d.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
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
		escapementCounter := model_filesystem.NewEscapementCountingScopeWalker()
		if err := path.Resolve(target, escapementCounter); err != nil {
			return fmt.Errorf("failed to resolve target of symbolic link %#v: %w", symlinkPath, err)
		}
		if levels := escapementCounter.GetLevels(); levels == nil || *levels > maximumEscapementLevels {
			*uncapturedSymlinkPaths = append(*uncapturedSymlinkPaths, symlinkPath)
		}
	}
	for name, child := range d.directories {
		if err := findUncapturedRepoPlatformSymlinks(child, loadOptions, dPath.Append(name), maximumEscapementLevels+1, uncapturedSymlinkPaths); err != nil {
			return err
		}
	}
	return nil
}

// SourceTreeEnvironmentForTesting is used to generate mocks for unit
// testing ComputeSourceTreeValue().
type SourceTreeEnvironmentForTesting SourceTreeEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

// changeTrackingDirectoryChildIsSymlink returns true if a path resolves
// to a directory that contains a symbolic link having a given name.
// False is returned if the path does not resolve to a directory.
func changeTrackingDirectoryChildIsSymlink[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
	directoryPath string,
	name path.Component,
) (bool, error) {
	resolver := newChangeTrackingDirectoryResolver(loadOptions, rootDirectory)
	if err := resolver.resolve(path.UNIXFormat.NewParser(directoryPath)); err != nil {
		if isDanglingSymlinkError(err) {
			return false, nil
		}
		return false, err
	}
	if _, isFile := resolver.getFile(); isFile {
		return false, nil
	}
	d := resolver.getCurrentDirectory()
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return false, err
	}
	_, ok := d.symlinks[name]
	return ok, nil
}

// getSourceFilePropertiesEnvironment contains the functions that
// getSourceFileProperties() depends on.
type getSourceFilePropertiesEnvironment[TReference any] interface {
	DirectoryAccessParametersObjectGetter[TReference]
	SourceTreeValueGetter[TReference]
}

// getSourceFileProperties returns the properties of a source file,
// following any symbolic links. If the file does not exist, an unset
// message is returned.
func getSourceFileProperties[TReference object.BasicReference](
	ctx context.Context,
	e getSourceFilePropertiesEnvironment[TReference],
	fileLabel label.CanonicalLabel,
) (model_core.Message[model_filesystem_pb.FilePropertiesView, TReference], error) {
	filePath := fileLabel.GetExternalRelativePath()
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	sourceTree := e.GetSourceTreeValue((&model_analysis_pb.SourceTree_KeyBuilder{}).SetPath(filePath))
	if !gotDirectoryReaders || !sourceTree.IsSet() {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, evaluation.ErrMissingDependency
	}

	r := newStoredDirectoryResolver(ctx, directoryReaders.DirectoryEntries, model_core.Nested(sourceTree, sourceTree.Message.GetRootDirectory()))
	if err := r.resolve(path.UNIXFormat.NewParser(filePath)); err != nil {
		if errors.Is(err, errSymlinkFollowingResolverFileNotFound) {
			return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, nil
		}
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, fmt.Errorf("failed to resolve path %#v: %w", filePath, err)
	}
	fileProperties, ok := r.getFile()
	if !ok {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, fmt.Errorf("path %#v resolves to a directory, while a file was expected", filePath)
	}
	return fileProperties, nil
}

type jsonOrderedMapEntry[T any] struct {
	key   string
	value T
}

// jsonOrderedMap can be used instead of map[string]T to unmarshal JSON
// objects where the original order of fields is preserved.
//
// This is necessary to unmarshal patches declared in source.json files
// that are served by Bazel Central Registry (BCR), as those need to be
// applied in the same order as they are listed in the JSON object.
//
// More details: https://github.com/bazelbuild/bazel/issues/25369
type jsonOrderedMap[T any] []jsonOrderedMapEntry[T]

func (m *jsonOrderedMap[T]) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	t, err := decoder.Token()
	if err != nil {
		return err
	}
	if t != json.Delim('{') {
		return errors.New("expected start of ordered map")
	}
	for {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		if keyToken == json.Delim('}') {
			return nil
		}
		key, ok := keyToken.(string)
		if !ok {
			return fmt.Errorf("unexpected token %s", keyToken)
		}

		var value T
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		*m = append(*m, jsonOrderedMapEntry[T]{
			key:   key,
			value: value,
		})
	}
}

// sourceJSON corresponds to the format of source.json files that are
// served by Bazel Central Registry (BCR).
type sourceJSON struct {
	Integrity   string                 `json:"integrity"`
	Overlay     jsonOrderedMap[string] `json:"overlay"`
	PatchStrip  int                    `json:"patch_strip"`
	Patches     jsonOrderedMap[string] `json:"patches"`
	StripPrefix string                 `json:"strip_prefix"`
	URL         string                 `json:"url"`
}

func (c *baseComputer[TReference, TMetadata]) fetchModuleFromRegistry(
	ctx context.Context,
	canonicalRepo label.CanonicalRepo,
	module label.Module,
	moduleDefinition model_analysis_pb.BuildListModule_DefinitionView,
	e SourceTreeEnvironment[TReference, TMetadata],
	singleVersionOverridePatchLabels []string,
	singleVersionOverridePatchCommands []string,
	singleVersionOverridePatchStrip int,
) (PatchedSourceTreeValue[TMetadata], error) {
	moduleName := module.String()
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	if !gotFileReader {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	sourceJSONURL, err := url.JoinPath(
		moduleDefinition.GetRegistryUrl(),
		"modules",
		moduleName,
		moduleDefinition.GetVersion(),
		"source.json",
	)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to construct URL for module %s with version %s in registry %#v: %w", moduleName, moduleDefinition.GetVersion(), moduleDefinition.GetRegistryUrl(), err)
	}

	sourceJSONContentsValue := e.GetHTTPFileContentsValue(
		(&model_analysis_pb.HttpFileContents_KeyBuilder{}).
			SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
				SetTarget((&model_fetch_pb.TargetBuilder{}).
					SetUrls(protorecord.BuildRepeatedString(sourceJSONURL)).Build()).Build()),
	)
	if !sourceJSONContentsValue.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	sourceJSONContentsValueExists := sourceJSONContentsValue.Message.GetExists()
	if !sourceJSONContentsValueExists.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("file at URL %#v does not exist", sourceJSONURL)
	}
	sourceJSONContentsEntry, err := model_filesystem.NewFileContentsEntry(
		model_core.Nested(sourceJSONContentsValue, sourceJSONContentsValue.Message.GetExists().GetContents()),
	)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid file contents: %w", err)
	}

	sourceJSONData, err := fileReader.FileReadAll(ctx, sourceJSONContentsEntry, 1<<20)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	var sourceJSON sourceJSON
	if err := json.Unmarshal(sourceJSONData, &sourceJSON); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid JSON contents for %#v: %w", sourceJSONURL, err)
	}

	archiveFormat, ok := inferArchiveFormatFromURL(sourceJSON.URL)
	if !ok {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("cannot derive archive format from file extension of URL %#v", sourceJSONURL)
	}

	integrity, err := parseSubresourceIntegrity(sourceJSON.Integrity)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid subresource integrity %#v in %#v: %w", sourceJSON.Integrity, sourceJSONURL, err)
	}

	// Download source archive and all patches that need to be
	// applied. Return all the errors at once - this way, anything
	// that needs downloading is done.
	missingDependencies := false
	archiveContentsValue := e.GetHTTPArchiveContentsValue((&model_analysis_pb.HttpArchiveContents_KeyBuilder{}).
		SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
			SetTarget((&model_fetch_pb.TargetBuilder{}).
				SetUrls(protorecord.BuildRepeatedString(sourceJSON.URL)).
				SetIntegrity(integrity.Build()).Build()).Build()).
		SetExtractOptions((&model_analysis_pb.ExtractOptionsBuilder{}).
			SetFormat(archiveFormat).
			Build()))
	if !archiveContentsValue.IsSet() {
		missingDependencies = true
	}

	// Process overlay files stored in source.json. These are files
	// that are added to the source archive, such as BUILD.bazel files
	// for projects that don't provide their own.
	overlayFiles := make([]overlayFile[TReference], 0, len(sourceJSON.Overlay)+1)
	for _, overlayEntry := range sourceJSON.Overlay {
		overlayURL, err := url.JoinPath(
			moduleDefinition.GetRegistryUrl(),
			"modules",
			moduleName,
			moduleDefinition.GetVersion(),
			"overlay",
			overlayEntry.key,
		)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to construct URL for overlay file %s of module %s with version %s in registry %#v: %w", overlayEntry.key, moduleName, moduleDefinition.GetVersion(), moduleDefinition.GetRegistryUrl(), err)
		}

		integrity, err := parseSubresourceIntegrity(overlayEntry.value)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid subresource integrity %#v for overlay file %#v: %w", overlayEntry.value, overlayURL, err)
		}

		overlayContentsValue := e.GetHTTPFileContentsValue((&model_analysis_pb.HttpFileContents_KeyBuilder{}).
			SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
				SetTarget((&model_fetch_pb.TargetBuilder{}).
					SetUrls(protorecord.BuildRepeatedString(overlayURL)).
					SetIntegrity(integrity.Build()).Build()).Build()))
		if !overlayContentsValue.IsSet() {
			missingDependencies = true
			continue
		}
		overlayContentsValueExists := overlayContentsValue.Message.GetExists()
		if !overlayContentsValueExists.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("overlay file at URL %#v does not exist", overlayURL)
		}

		overlayFiles = append(overlayFiles, overlayFile[TReference]{
			filename: overlayEntry.key,
			contents: model_core.Nested(overlayContentsValue, overlayContentsValue.Message.GetExists().GetContents()),
		})
	}

	// Obtain the MODULE.bazel file that was used to perform module
	// resolution, which is the one stored in the registry. It may
	// differ from the one contained in the source archive.
	moduleFileContentsValue := e.GetModuleDotBazelContentsValue((&model_analysis_pb.ModuleDotBazelContents_KeyBuilder{}).
		SetModuleInstance(module.ToModuleInstance(nil).String()))
	if !moduleFileContentsValue.IsSet() {
		missingDependencies = true
	}

	// Process patches stored in source.json.
	patchesToApply := make([]patchToApply[TReference], 0, len(sourceJSON.Patches)+len(singleVersionOverridePatchLabels))
	for _, patchEntry := range sourceJSON.Patches {
		patchURL, err := url.JoinPath(
			moduleDefinition.GetRegistryUrl(),
			"modules",
			moduleName,
			moduleDefinition.GetVersion(),
			"patches",
			patchEntry.key,
		)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to construct URL for patch %s of module %s with version %s in registry %#v: %w", patchEntry.key, moduleName, moduleDefinition.GetVersion(), moduleDefinition.GetRegistryUrl(), err)
		}

		integrity, err := parseSubresourceIntegrity(patchEntry.value)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid subresource integrity %#v for patch %#v: %w", patchEntry.value, patchURL, err)
		}

		patchContentsValue := e.GetHTTPFileContentsValue((&model_analysis_pb.HttpFileContents_KeyBuilder{}).
			SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
				SetTarget((&model_fetch_pb.TargetBuilder{}).
					SetUrls(protorecord.BuildRepeatedString(patchURL)).
					SetIntegrity(integrity.Build()).Build()).Build()))
		if !patchContentsValue.IsSet() {
			missingDependencies = true
			continue
		}
		patchContentsValueExists := patchContentsValue.Message.GetExists()
		if !patchContentsValueExists.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("patch at URL %#v does not exist", patchEntry.key)
		}

		patchContentsEntry, err := model_filesystem.NewFileContentsEntry(
			model_core.Nested(patchContentsValue, patchContentsValue.Message.GetExists().GetContents()),
		)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid file contents for patch %#v: %w", patchEntry.key, err)
		}

		patchesToApply = append(patchesToApply, patchToApply[TReference]{
			filename:          patchEntry.key,
			strip:             sourceJSON.PatchStrip,
			fileContentsEntry: patchContentsEntry,
		})
	}

	// If a single_version_override() is present, we may need to
	// apply additional patches.
	for _, patchLabelStr := range singleVersionOverridePatchLabels {
		patchLabel, err := label.NewCanonicalLabel(patchLabelStr)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid single version override patch label %#v: %w", patchLabelStr, err)
		}
		patchProperties, err := getSourceFileProperties(ctx, e, patchLabel)
		if err != nil {
			if errors.Is(err, evaluation.ErrMissingDependency) {
				missingDependencies = true
				continue
			}
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("patch %#v: %w", patchLabelStr, err)
		}
		if !patchProperties.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("patch %#v does not exist", patchLabelStr)
		}

		patchContentsEntry, err := model_filesystem.NewFileContentsEntry(
			model_core.Nested(patchProperties, patchProperties.Message.GetContents()),
		)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("invalid file contents for patch %#v: %s", patchLabelStr, err)
		}

		patchesToApply = append(patchesToApply, patchToApply[TReference]{
			filename:          patchLabelStr,
			strip:             singleVersionOverridePatchStrip,
			fileContentsEntry: patchContentsEntry,
		})
	}

	if missingDependencies {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	archiveContentsValueExists := archiveContentsValue.Message.GetExists()
	if !archiveContentsValueExists.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("file at URL %#v does not exist", sourceJSON.URL)
	}
	// The source archive becomes the root of the repo without
	// passing through relativizeSymlinks(), so symbolic links may
	// not point outside of it.
	if contents := archiveContentsValueExists.GetContents(); !contents.HasMaximumSymlinkEscapementLevels() || contents.GetMaximumSymlinkEscapementLevels() != 0 {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("source archive at URL %#v contains one or more symbolic links that potentially escape the archive's root directory", sourceJSON.URL)
	}

	// Replace MODULE.bazel with the one that was used to perform
	// module resolution. As patches to MODULE.bazel are ignored,
	// this ensures that the repo's MODULE.bazel file is identical
	// to what was used to perform module resolution.
	overlayFiles = append(overlayFiles, overlayFile[TReference]{
		filename: dotbazel.ModuleFilename,
		contents: model_core.Nested(moduleFileContentsValue, moduleFileContentsValue.Message.GetContents()),
	})

	// TODO: Process singleVersionOverridePatchCommands!

	return c.applyPatches(
		ctx,
		e,
		canonicalRepo,
		model_core.Nested(archiveContentsValue, archiveContentsValue.Message.GetExists().GetContents()),
		sourceJSON.StripPrefix,
		overlayFiles,
		patchesToApply,
	)
}

// overlayFile is a file that is added to a source archive of a module
// prior to applying any patches.
type overlayFile[TReference object.BasicReference] struct {
	filename string
	contents model_core.Message[model_filesystem_pb.FileContentsView, TReference]
}

type patchToApply[TReference object.BasicReference] struct {
	filename          string
	strip             int
	fileContentsEntry model_filesystem.FileContentsEntry[TReference]
}

type applyPatchesEnvironment[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	model_core.ObjectCapturer[TReference, TMetadata]

	DirectoryCreationParametersObjectGetter
	DirectoryAccessParametersObjectGetter[TReference]
	FileCreationParametersObjectGetter
	FileAccessParametersObjectGetter[TReference]
}

func (c *baseComputer[TReference, TMetadata]) applyPatches(
	ctx context.Context,
	e applyPatchesEnvironment[TReference, TMetadata],
	canonicalRepo label.CanonicalRepo,
	rootRef model_core.Message[model_filesystem_pb.DirectoryReferenceView, TReference],
	stripPrefix string,
	overlayFiles []overlayFile[TReference],
	patches []patchToApply[TReference],
) (PatchedSourceTreeValue[TMetadata], error) {
	fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
	directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	if !gotFileReader || !gotDirectoryCreationParameters || !gotDirectoryReaders || !gotFileCreationParameters {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	rootDirectory := &changeTrackingDirectory[TReference, TMetadata]{
		unmodifiedDirectory: newUnmodifiedDirectoryFromReference(rootRef),
	}

	// Strip the provided directory prefix.
	loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
		context:                ctx,
		directoryEntriesReader: directoryReaders.DirectoryEntries,
	}
	rootDirectoryResolver := changeTrackingDirectoryResolver[TReference, TMetadata]{
		loadOptions: loadOptions,
		stack:       util.NewNonEmptyStack(rootDirectory),
	}
	if err := path.Resolve(
		path.UNIXFormat.NewParser(stripPrefix),
		path.NewRelativeScopeWalker(&rootDirectoryResolver),
	); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to strip prefix %#v from contents: %w", stripPrefix, err)
	}
	rootDirectory = rootDirectoryResolver.stack.Peek()

	// Add overlay files. Like Bazel, do this before applying patches,
	// so that patches may modify these files.
	addOverlayFile := func(overlay overlayFile[TReference]) error {
		r := &changeTrackingDirectoryNewFileResolver[TReference, TMetadata]{
			loadOptions: loadOptions,
			stack:       util.NewNonEmptyStack(rootDirectory),
		}
		if err := path.Resolve(
			path.UNIXFormat.NewParser(overlay.filename),
			path.NewRelativeScopeWalker(r),
		); err != nil {
			return fmt.Errorf("cannot resolve path of overlay file %#v: %w", overlay.filename, err)
		}
		if r.TerminalName == nil {
			return fmt.Errorf("path of overlay file %#v does not resolve to a file", overlay.filename)
		}
		if err := r.stack.Peek().setFile(
			loadOptions,
			*r.TerminalName,
			&changeTrackingFile[TReference, TMetadata]{
				contents: unmodifiedFileContents[TReference, TMetadata]{
					contents: overlay.contents,
				},
			},
		); err != nil {
			return fmt.Errorf("cannot add overlay file %#v: %w", overlay.filename, err)
		}
		return nil
	}
	for _, overlay := range overlayFiles {
		if err := addOverlayFile(overlay); err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, err
		}
	}

	patchedFiles, err := c.filePool.NewFile(pool.ZeroHoleSource, 0)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	defer patchedFiles.Close()
	patchedFilesWriter := model_filesystem.NewSectionWriter(patchedFiles)

	for _, patch := range patches {
		err = applyPatch(
			ctx,
			rootDirectory,
			loadOptions,
			patch.strip,
			fileReader,
			func() (io.Reader, error) {
				return fileReader.FileOpenRead(ctx, patch.fileContentsEntry, 0), nil
			},
			patchedFiles,
			patchedFilesWriter,
			/* ignoreModuleFile = */ true,
		)
		if err != nil {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("patch %q: %w", patch.filename, err)
		}
	}

	// Repos fetched from registries cannot contain symbolic
	// links pointing to other repos. Place the repo in an empty
	// source tree as is.
	return c.returnSourceTree(
		ctx,
		e,
		&changeTrackingDirectory[TReference, TMetadata]{
			directories: map[path.Component]*changeTrackingDirectory[TReference, TMetadata]{
				path.MustNewComponent(canonicalRepo.String()): rootDirectory,
			},
		},
		directoryCreationParameters,
		directoryReaders,
		fileCreationParameters,
		patchedFiles,
	)
}

func (c *baseComputer[TReference, TMetadata]) fetchModuleExtensionRepo(ctx context.Context, canonicalRepo label.CanonicalRepo, apparentRepo label.ApparentRepo, e SourceTreeEnvironment[TReference, TMetadata], starlarkValueEncoders *StarlarkValueEncoders[TReference]) (PatchedSourceTreeValue[TMetadata], error) {
	// Obtain the definition of the declared repo.
	repoValue := e.GetModuleExtensionRepoValue((&model_analysis_pb.ModuleExtensionRepo_KeyBuilder{}).
		SetCanonicalRepo(canonicalRepo.String()))
	if !repoValue.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	repo := repoValue.Message.GetDefinition()
	if !repo.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, errors.New("no repo definition present")
	}
	return c.fetchRepo(
		ctx,
		canonicalRepo,
		apparentRepo,
		model_core.Nested(repoValue, repo),
		e,
		starlarkValueEncoders,
	)
}

func (c *baseComputer[TReference, TMetadata]) fetchRepo(ctx context.Context, canonicalRepo label.CanonicalRepo, apparentRepo label.ApparentRepo, repo model_core.Message[model_starlark_pb.Repo_DefinitionView, TReference], e SourceTreeEnvironment[TReference, TMetadata], starlarkValueEncoders *StarlarkValueEncoders[TReference]) (PatchedSourceTreeValue[TMetadata], error) {
	valueReaders := &starlarkValueEncoders.Readers
	// Obtain the definition of the repository rule used by the repo.
	rootModuleValue := e.GetRootModuleValue(&model_analysis_pb.RootModule_KeyBuilder{})
	allBuiltinsModulesNames := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
	repositoryRuleDefinition, repositoryRuleIdentifier, err := getRepositoryRuleDefinition(e, repo.Message.GetRepositoryRuleIdentifier())
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	if !repositoryRuleDefinition.IsSet() || !allBuiltinsModulesNames.IsSet() || !rootModuleValue.IsSet() {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	rootModuleName, err := label.NewModule(rootModuleValue.Message.GetRootModuleName())
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	rootRepo := rootModuleName.ToModuleInstance(nil).GetBareCanonicalRepo()
	rootPackage := rootRepo.GetRootPackage()

	thread, err := c.newStarlarkThread(ctx, e, starlarkValueEncoders, allBuiltinsModulesNames.Message.GetBuiltinsModuleNames().ToSlice())
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	implementation, repositoryRuleAttrs, err := c.decodeRepositoryRule(thread, repositoryRuleDefinition)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	attrs := map[string]any{
		"name": eval.String(canonicalRepo.String()),
	}

	var errIter error
	attrValues := maps.Collect(
		model_starlark.AllStructFields(
			ctx,
			valueReaders.ListView,
			model_core.Nested(repo, repo.Message.GetAttrValues()),
			&errIter,
		),
	)
	if errIter != nil {
		return PatchedSourceTreeValue[TMetadata]{}, errIter
	}

	for _, publicAttr := range repositoryRuleAttrs.Public {
		if value, ok := attrValues[publicAttr.Name]; ok {
			decodedValue, err := model_starlark.DecodeValue[TReference, TMetadata](
				thread, value,
				/* currentIdentifier = */ nil,
			)
			if err != nil {
				return PatchedSourceTreeValue[TMetadata]{}, err
			}

			// Determine the attribute type, so that the provided value can be canonicalized.
			canonicalizer := publicAttr.AttrType.GetCanonicalizer(rootPackage)
			canonicalizedValue, err := canonicalizer.Canonicalize(thread, decodedValue)
			if err != nil {
				return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("canonicalize attribute %#v: %w", publicAttr.Name, err)
			}
			attrs[publicAttr.Name] = canonicalizedValue
			delete(attrValues, publicAttr.Name)
		} else if d := publicAttr.Default; d != nil {
			attrs[publicAttr.Name] = d
		} else {
			return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("missing value for mandatory attribute %#v", publicAttr.Name)
		}
	}
	if len(attrValues) > 0 {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("unknown attribute %#v", slices.Min(slices.Collect(maps.Keys(attrValues))))
	}

	for name, value := range repositoryRuleAttrs.Private {
		attrs[name] = value
	}

	// Invoke the implementation function.
	subdirectoryComponents := []path.Component{
		model_starlark.ComponentExternal,
		path.MustNewComponent(canonicalRepo.String()),
	}
	mrc, err := c.newModuleOrRepositoryContext(ctx, e, subdirectoryComponents, "repository rule", repositoryRuleIdentifier)
	if err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	defer mrc.release()

	// These are needed at the end to create the directory Merkle tree.
	mrc.maybeGetDirectoryCreationParameters()
	mrc.maybeGetDirectoryReaders()
	mrc.maybeGetFileCreationParameters()

	_, err = eval.Call(thread, implementation, eval.Args{Positional: /* args = */ []eval.Value{
		&repositoryContext[TReference, TMetadata]{
			moduleOrRepositoryContext: mrc,
			canonicalRepo:             canonicalRepo,
			originalName:              apparentRepo,
			rootRepoComponent:         path.MustNewComponent(rootRepo.String()),
			attrs:                     model_starlark.NewStructFromDict[TReference, TMetadata](nil, attrs),
		},
	}, Named:/* kwargs = */ nil})
	if err != nil {
		var evalErr *eval.Error
		if !errors.Is(err, evaluation.ErrMissingDependency) && errors.As(err, &evalErr) {
			return PatchedSourceTreeValue[TMetadata]{}, errors.New(evalErr.Backtrace())
		}
		return PatchedSourceTreeValue[TMetadata]{}, err
	}

	if err := mrc.relativizeSymlinks(1); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}

	if _, err := mrc.resolveRepoDirectory(); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}
	if mrc.directoryCreationParameters == nil ||
		mrc.directoryReaders == nil ||
		mrc.fileCreationParameters == nil {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	// Create a source tree containing the resulting
	// external/${repo} directory, and anything that symbolic links
	// contained within can reach. The input root contains the
	// source trees of all other repos that were accessed by the
	// repo rule, meaning that this can be done without requesting
	// any additional values. Symbolic links pointing to locations
	// that are not present in the input root are left dangling.
	copier := newFileAndDependenciesCopier[TReference, TMetadata](mrc.directoryLoadOptions)
	copier.allowDanglingSymlinks = true
	var reposRootDirectory changeTrackingDirectory[TReference, TMetadata]
	if err := copier.copyFileAndDependencies(
		copier.newResolver(mrc.inputRootDirectory.directories[model_starlark.ComponentExternal], &reposRootDirectory),
		path.UNIXFormat.NewParser(canonicalRepo.String()),
		/* fileType = */ nil,
	); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, fmt.Errorf("failed to create source tree: %w", err)
	}

	return c.returnSourceTree(
		ctx,
		e,
		&reposRootDirectory,
		mrc.directoryCreationParameters,
		mrc.directoryReaders,
		mrc.fileCreationParameters,
		mrc.patchedFiles,
	)
}

// returnSourceTree creates a SourceTree value, given a directory
// containing repos as siblings.
func (*baseComputer[TReference, TMetadata]) returnSourceTree(
	ctx context.Context,
	e model_core.ObjectCapturer[TReference, TMetadata],
	reposRootDirectory *changeTrackingDirectory[TReference, TMetadata],
	directoryCreationParameters *model_filesystem.DirectoryCreationParameters,
	directoryReaders *DirectoryReaders[TReference],
	fileCreationParameters *model_filesystem.FileCreationParameters,
	patchedFiles io.ReaderAt,
) (PatchedSourceTreeValue[TMetadata], error) {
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
					fileCreationParameters: fileCreationParameters,
					fileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
					patchedFiles:           patchedFiles,
					objectCapturer:         e,
				},
				directory: reposRootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedSourceTreeValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.SourceTree_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	return model_core.NewPatchedMessage(value, patcher), nil
}

// fetchCanonicalRepo fetches the contents of a repo, and returns a
// SourceTree value containing it.
func (c *baseComputer[TReference, TMetadata]) fetchCanonicalRepo(ctx context.Context, canonicalRepo label.CanonicalRepo, e SourceTreeEnvironment[TReference, TMetadata]) (PatchedSourceTreeValue[TMetadata], error) {
	starlarkValueEncoders, gotStarlarkValueEncoders := getStarlarkValueEncoders(e)
	if !gotStarlarkValueEncoders {
		return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	if _, apparentRepo, ok := canonicalRepo.GetModuleExtension(); ok {
		return c.fetchModuleExtensionRepo(ctx, canonicalRepo, apparentRepo, e, starlarkValueEncoders)
	}

	moduleInstance := canonicalRepo.GetModuleInstance()
	if _, ok := moduleInstance.GetModuleVersion(); ok {
		// TODO: Check for multiple version overrides.
	} else {
		// See if this is one of the modules for which sources
		// are provided. If so, return a repo value immediately.
		// This allows any files contained within to be accessed
		// without processing MODULE.bazel. This prevents cyclic
		// dependencies.
		//
		// Check to see if the client overrode this module manually.
		moduleName := moduleInstance.GetModule().String()
		localOverride := e.GetModuleWithLocalOverrideRootDirectoryValue((&model_analysis_pb.ModuleWithLocalOverrideRootDirectory_KeyBuilder{}).
			SetModuleName(moduleName))
		if !localOverride.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		if localOverrideRootDirectoryReference := localOverride.Message.GetRootDirectoryReference(); localOverrideRootDirectoryReference.IsSet() {
			// Found matching module. Place it in an empty
			// source tree as is.
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters || !gotDirectoryReaders {
				return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
			}
			return c.returnSourceTree(
				ctx,
				e,
				&changeTrackingDirectory[TReference, TMetadata]{
					directories: map[path.Component]*changeTrackingDirectory[TReference, TMetadata]{
						path.MustNewComponent(canonicalRepo.String()): {
							unmodifiedDirectory: newUnmodifiedDirectoryFromReference(
								model_core.Nested(localOverride, localOverrideRootDirectoryReference),
							),
						},
					},
				},
				directoryCreationParameters,
				directoryReaders,
				/* fileCreationParameters = */ nil,
				/* patchedFiles = */ nil,
			)
		}

		// Check to see if there is a MODULE.bazel override for this module.
		var singleVersionOverridePatchLabels, singleVersionOverridePatchCommands []string
		var singleVersionOverridePatchStrip int
		overrideDefinitionValue := e.GetModuleOverrideDefinitionValue((&model_analysis_pb.ModuleOverrideDefinition_KeyBuilder{}).
			SetModuleName(moduleName))
		if !overrideDefinitionValue.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		if overrideDefinition := overrideDefinitionValue.Message.GetDefinition(); overrideDefinition.IsSet() {
			// Found the remote override
			override := overrideDefinition
			switch override.WhichKind() {
			case model_analysis_pb.ModuleOverride_Definition_RepositoryRule_case:
				return c.fetchRepo(
					ctx,
					canonicalRepo,
					canonicalRepo.GetModuleInstance().GetModule().ToApparentRepo(),
					model_core.Nested(overrideDefinitionValue, override.GetRepositoryRule()),
					e,
					starlarkValueEncoders,
				)
			case model_analysis_pb.ModuleOverride_Definition_SingleVersion_case:
				// Any version and registry provided to
				// single_version_override() have already
				// been taken into account while computing
				// the build list.
				singleVersionOverridePatchLabels = override.GetSingleVersion().GetPatchLabels().ToSlice()
				singleVersionOverridePatchCommands = override.GetSingleVersion().GetPatchCommands().ToSlice()
				singleVersionOverridePatchStrip = int(override.GetSingleVersion().GetPatchStrip())
			case model_analysis_pb.ModuleOverride_Definition_MultipleVersions_case:
				return PatchedSourceTreeValue[TMetadata]{}, errors.New("module has a multiple version override, meaning that the module instance must contain a version number")
			default:
				return PatchedSourceTreeValue[TMetadata]{}, errors.New("unknown module override type")
			}
		}

		// If a version of the module is selected as
		// part of the final build list, we can download
		// that exact version.
		moduleDefinitionValue := e.GetFinalBuildListModuleDefinitionValue((&model_analysis_pb.FinalBuildListModuleDefinition_KeyBuilder{}).
			SetModuleName(moduleName))
		if !moduleDefinitionValue.IsSet() {
			return PatchedSourceTreeValue[TMetadata]{}, evaluation.ErrMissingDependency
		}
		if moduleDefinition := moduleDefinitionValue.Message.GetDefinition(); moduleDefinition.IsSet() {
			return c.fetchModuleFromRegistry(
				ctx,
				canonicalRepo,
				moduleInstance.GetModule(),
				moduleDefinition,
				e,
				singleVersionOverridePatchLabels,
				singleVersionOverridePatchCommands,
				singleVersionOverridePatchStrip,
			)
		}
	}

	return PatchedSourceTreeValue[TMetadata]{}, errors.New("repo not found")
}
