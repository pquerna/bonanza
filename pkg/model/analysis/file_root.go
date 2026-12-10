package analysis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/label"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/search"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

type getStarlarkFilePropertiesEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] interface {
	getFileRootDirectoryEnvironment[TReference, TMetadata]

	DirectoryAccessParametersObjectGetter[TReference]
}

// getStarlarkFileProperties returns the properties of a file that is
// either a source file or an output file.
func getStarlarkFileProperties[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](ctx context.Context, e getStarlarkFilePropertiesEnvironment[TReference, TMetadata], f model_core.Message[model_starlark_pb.FileView, TReference]) (model_core.Message[model_filesystem_pb.FilePropertiesView, TReference], error) {
	directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
	if !gotDirectoryReaders {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, evaluation.ErrMissingDependency
	}
	d, err := getFileRootDirectory(ctx, e, directoryReaders.DirectoryEntries, f, model_analysis_pb.DirectoryLayout_INPUT_ROOT)
	if err != nil {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, err
	}
	fileProperties, isFile, err := d.resolveFile(ctx, directoryReaders.DirectoryEntries)
	if err != nil {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, err
	}
	if !isFile {
		return model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]{}, fmt.Errorf("path %#v resolves to a directory, while a file was expected", d.filePath)
	}
	return fileProperties, nil
}

func getPackageOutputDirectoryComponents[TReference object.BasicReference](configurationReference model_core.Message[model_core_pb.DecodableReferenceView, TReference], canonicalPackage label.CanonicalPackage, directoryLayout model_analysis_pb.DirectoryLayout) ([]path.Component, error) {
	var components []path.Component
	switch directoryLayout {
	case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
		// TODO: Add more utility functions to pkg/label, so that we
		// don't need to call path.MustNewComponent() from here.
		configurationComponent, err := model_starlark.ConfigurationReferenceToComponent(configurationReference)
		if err != nil {
			return nil, err
		}
		components = append(
			components,
			model_starlark.ComponentBazelOut,
			path.MustNewComponent(configurationComponent),
			model_starlark.ComponentBin,
			model_starlark.ComponentExternal,
		)
	case model_analysis_pb.DirectoryLayout_RUNFILES:
	default:
		return nil, errors.New("unknown directory layout")
	}
	components = append(components, path.MustNewComponent(canonicalPackage.GetCanonicalRepo().String()))
	for packageComponent := range strings.FieldsFuncSeq(canonicalPackage.GetPackagePath(), func(r rune) bool { return r == '/' }) {
		components = append(components, path.MustNewComponent(packageComponent))
	}
	return components, nil
}

func fileGetPathInDirectoryLayout[TReference object.BasicReference](f model_core.Message[model_starlark_pb.FileView, TReference], directoryLayout model_analysis_pb.DirectoryLayout) (string, error) {
	switch directoryLayout {
	case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
		return model_starlark.FileGetInputRootPath(f, nil)
	case model_analysis_pb.DirectoryLayout_RUNFILES:
		return model_starlark.FileGetRunfilesPath(f)
	default:
		return "", errors.New("unknown directory layout")
	}
}

// fileAndDependenciesCopierDirectory is a pair of directories that is
// tracked by fileAndDependenciesCopier: a directory in the source
// hierarchy, and the corresponding directory in the hierarchy that is
// being constructed.
type fileAndDependenciesCopierDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	source *changeTrackingDirectory[TReference, TMetadata]
	target *changeTrackingDirectory[TReference, TMetadata]
}

// fileAndDependenciesCopierResolver resolves paths within the source
// hierarchy of fileAndDependenciesCopier, while copying all directories,
// files and symbolic links that are traversed into the target
// hierarchy.
type fileAndDependenciesCopierResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] = symlinkFollowingResolver[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]

// fileAndDependenciesCopier is responsible for copying files out of
// repos or the output root directories of target action results to a
// new directory hierarchy. This is used to extract individual files
// out of repos or target action results (e.g., just "foo.o", even
// though a target action also yields a "foo.d").
type fileAndDependenciesCopier[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	loadOptions        *changeTrackingDirectoryLoadOptions[TReference]
	directoriesScanned map[*changeTrackingDirectory[TReference, TMetadata]]struct{}

	// If set, symbolic links contained in copied directories whose
	// targets do not exist are left dangling, as opposed to causing
	// copying to fail.
	allowDanglingSymlinks bool
}

func newFileAndDependenciesCopier[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	loadOptions *changeTrackingDirectoryLoadOptions[TReference],
) *fileAndDependenciesCopier[TReference, TMetadata] {
	return &fileAndDependenciesCopier[TReference, TMetadata]{
		loadOptions:        loadOptions,
		directoriesScanned: map[*changeTrackingDirectory[TReference, TMetadata]]struct{}{},
	}
}

// newResolver creates a resolver that can be passed to
// copyFileAndDependencies(), which copies from one root directory to
// another.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) newResolver(sourceRootDirectory, targetRootDirectory *changeTrackingDirectory[TReference, TMetadata]) *fileAndDependenciesCopierResolver[TReference, TMetadata] {
	return newSymlinkFollowingResolver[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]](
		c,
		fileAndDependenciesCopierDirectory[TReference, TMetadata]{
			source: sourceRootDirectory,
			target: targetRootDirectory,
		},
	)
}

// lookupNode is called by fileAndDependenciesCopierResolver to look up
// a node in the source hierarchy. The node is copied into the target
// hierarchy, so that symbolic links can also be resolved there.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) lookupNode(d fileAndDependenciesCopierDirectory[TReference, TMetadata], name path.Component) (symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]], bool, error) {
	var badNode symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]
	sourceNode, ok, err := (&changeTrackingDirectoryResolverBackend[TReference, TMetadata]{
		loadOptions: c.loadOptions,
	}).lookupNode(d.source, name)
	if err != nil || !ok {
		return badNode, ok, err
	}
	switch sourceNode.kind {
	case symlinkFollowingResolverNodeKindDirectory:
		targetChild, err := d.target.getOrCreateDirectory(name)
		if err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind: symlinkFollowingResolverNodeKindDirectory,
			directory: fileAndDependenciesCopierDirectory[TReference, TMetadata]{
				source: sourceNode.directory,
				target: targetChild,
			},
		}, true, nil
	case symlinkFollowingResolverNodeKindFile:
		if err := d.target.setFile(c.loadOptions, name, sourceNode.file); err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind: symlinkFollowingResolverNodeKindFile,
			file: sourceNode.file,
		}, true, nil
	default:
		if err := d.target.setSymlink(nil, name, sourceNode.symlinkTarget); err != nil {
			return badNode, false, err
		}
		return symlinkFollowingResolverNode[fileAndDependenciesCopierDirectory[TReference, TMetadata], *changeTrackingFile[TReference, TMetadata]]{
			kind:          symlinkFollowingResolverNodeKindSymlink,
			symlinkTarget: sourceNode.symlinkTarget,
		}, true, nil
	}
}

// copyFileAndDependencies extracts a single file or directory from the
// source hierarchy and places it in the target hierarchy, starting
// resolution at the current directory of the provided resolver. Any
// symbolic links that need to be traversed are copied as well, and so
// is anything that symbolic links contained in a copied directory can
// reach.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) copyFileAndDependencies(
	r *fileAndDependenciesCopierResolver[TReference, TMetadata],
	filePath path.Parser,
	fileType *model_starlark_pb.File_Owner_Type,
) error {
	if err := r.resolve(filePath); err != nil {
		return fmt.Errorf("failed to resolve path: %w", err)
	}

	if _, isFile := r.getFile(); isFile {
		// The file itself has already been copied by lookupNode().
		if fileType != nil && *fileType != model_starlark_pb.File_Owner_FILE {
			return fmt.Errorf("path %#v resolves to a file, while a directory was expected", filePath)
		}
		return nil
	}

	if fileType != nil && *fileType != model_starlark_pb.File_Owner_DIRECTORY {
		return fmt.Errorf("path %#v resolves to a directory, while a file was expected", filePath)
	}
	d := r.getCurrentDirectory()
	if err := d.target.mergeDirectory(d.source, c.loadOptions); err != nil {
		return err
	}
	return c.scanDirectoryDependencies(r, 0)
}

// scanDirectoryDependencies visits all symbolic links in a directory
// hierarchy and ensures their targets are copied over into the newly
// created directory hierarchy as well.
func (c *fileAndDependenciesCopier[TReference, TMetadata]) scanDirectoryDependencies(
	r *fileAndDependenciesCopierResolver[TReference, TMetadata],
	maximumEscapementLevels uint32,
) error {
	// Prevent cyclic scanning of directories.
	d := r.getCurrentDirectory()
	if _, ok := c.directoriesScanned[d.target]; ok {
		return nil
	}
	c.directoriesScanned[d.target] = struct{}{}

	if d.target.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels) {
		// This directory does not contain any symlinks that
		// escape the directory that was copied. This means that
		// there is no need to traverse it.
		return nil
	}

	if err := d.target.maybeLoadContents(c.loadOptions); err != nil {
		return err
	}
	if err := d.source.maybeLoadContents(c.loadOptions); err != nil {
		return err
	}

	for name, targetChild := range d.target.directories {
		r.pushDirectory(name, fileAndDependenciesCopierDirectory[TReference, TMetadata]{
			source: d.source.directories[name],
			target: targetChild,
		})
		err := c.scanDirectoryDependencies(r, maximumEscapementLevels+1)
		r.popDirectory()
		if err != nil {
			return err
		}
	}

	for _, target := range d.target.symlinks {
		if err := c.copyFileAndDependencies(
			r.clone(),
			target,
			/* fileType = */ nil,
		); err != nil && (!c.allowDanglingSymlinks || !isDanglingSymlinkError(err)) {
			return err
		}
	}
	return nil
}

func (c *baseComputer[TReference, TMetadata]) ComputeFileRootValue(ctx context.Context, key model_core.Message[model_analysis_pb.FileRoot_KeyView, TReference], e FileRootEnvironment[TReference, TMetadata]) (PatchedFileRootValue[TMetadata], error) {
	f := model_core.Nested(key, key.Message.GetFile())
	if !f.Message.IsSet() {
		return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("no file provided")
	}
	fileLabel, err := label.NewCanonicalLabel(f.Message.GetLabel())
	if err != nil {
		return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid file label: %w", err)
	}

	if o := f.Message.GetOwner(); o.IsSet() {
		targetName, err := label.NewTargetName(o.GetTargetName())
		if err != nil {
			return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid target name: %w", err)
		}

		variant := model_core.Nested(f, o.GetVariant())
		targetLabel := fileLabel.GetCanonicalPackage().AppendTargetName(targetName)
		patchedVariant := model_core.Patch(e, variant)
		output := e.GetTargetOutputValue(
			model_core.NewPatchedMessage(
				(&model_analysis_pb.TargetOutput_KeyBuilder{}).
					SetLabel(targetLabel.String()).
					SetVariant(patchedVariant.Message).
					SetPackageRelativePath(fileLabel.GetTargetName().String()),
				patchedVariant.Patcher,
			),
		)
		if !output.IsSet() {
			return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
		}

		// TODO: Process output definitions using views.
		source := output.Message.GetDefinition()
		switch source.WhichSource() {
		case model_analysis_pb.TargetOutputDefinition_ActionId_case:
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
			patchedVariant := model_core.Patch(e, variant)
			targetActionResult := e.GetTargetActionResultValue(
				model_core.NewPatchedMessage(
					(&model_analysis_pb.TargetActionResult_KeyBuilder{}).
						SetId((&model_analysis_pb.TargetActionIdBuilder{}).
							SetLabel(targetLabel.String()).
							SetVariant(patchedVariant.Message).
							SetActionId(source.GetActionId()).Build()),
					patchedVariant.Patcher,
				),
			)
			if !gotDirectoryCreationParameters || !gotDirectoryReaders || !targetActionResult.IsSet() {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			// Target actions may emit multiple outputs, but
			// we should return a file root that only
			// contains a single output. Create a new
			// directory hierarchy that only contains a copy
			// of the file that was requested (and any
			// symlink targets).
			originalOutputRootDirectory := changeTrackingDirectory[TReference, TMetadata]{
				unmodifiedDirectory: newUnmodifiedDirectoryFromContents(model_core.Nested(targetActionResult, targetActionResult.Message.GetOutputRoot())),
			}
			filePath, err := model_starlark.FileGetInputRootPath(f, nil)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			filePathParser := path.UNIXFormat.NewParser(filePath)
			loadOptions := &changeTrackingDirectoryLoadOptions[TReference]{
				context:                ctx,
				directoryEntriesReader: directoryReaders.DirectoryEntries,
			}
			trimmedOutputRootDirectory := &changeTrackingDirectory[TReference, TMetadata]{}
			copier := newFileAndDependenciesCopier[TReference, TMetadata](loadOptions)
			if err := copier.copyFileAndDependencies(
				copier.newResolver(&originalOutputRootDirectory, trimmedOutputRootDirectory),
				filePathParser,
				ptrTo(o.GetType()),
			); err != nil {
				if !errors.Is(err, errSymlinkFollowingResolverFileNotFound) {
					return PatchedFileRootValue[TMetadata]{}, err
				}

				// Target action outputs contain one or
				// more symbolic links pointing to files
				// that were provided as inputs. Merge
				// the input root of the action with the
				// outputs and retry.
				//
				// We only try to do this when needed,
				// as it's only rarely the case that
				// such dependencies exist.
				patchedVariant := model_core.Patch(e, variant)
				targetActionInputRoot := e.GetTargetActionInputRootValue(
					model_core.NewPatchedMessage(
						(&model_analysis_pb.TargetActionInputRoot_KeyBuilder{}).
							SetId((&model_analysis_pb.TargetActionIdBuilder{}).
								SetLabel(targetLabel.String()).
								SetVariant(patchedVariant.Message).
								SetActionId(source.GetActionId()).Build()),
						patchedVariant.Patcher,
					),
				)
				if !targetActionInputRoot.IsSet() {
					return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
				}
				if err := originalOutputRootDirectory.mergeDirectoryMessage(
					newUnmodifiedDirectoryFromReference(model_core.Nested(targetActionInputRoot, targetActionInputRoot.Message.GetInputRootReference())),
					loadOptions,
				); err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}

				copier := newFileAndDependenciesCopier[TReference, TMetadata](loadOptions)
				trimmedOutputRootDirectory = &changeTrackingDirectory[TReference, TMetadata]{}
				if err = copier.copyFileAndDependencies(
					copier.newResolver(&originalOutputRootDirectory, trimmedOutputRootDirectory),
					filePathParser,
					ptrTo(o.GetType()),
				); err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}
			}

			switch key.Message.GetDirectoryLayout() {
			case model_analysis_pb.DirectoryLayout_INPUT_ROOT:
				return createFileRootFromChangeTrackingDirectory(
					ctx,
					e,
					directoryReaders.DirectoryEntries,
					directoryCreationParameters,
					trimmedOutputRootDirectory,
				)
			case model_analysis_pb.DirectoryLayout_RUNFILES:
				// Merge the bazel-out/*/bin/external/*
				// directories into external/*.
				externalDirectory, err := trimmedOutputRootDirectory.getOrCreateDirectory(model_starlark.ComponentExternal)
				if err != nil {
					return PatchedFileRootValue[TMetadata]{}, err
				}
				if bazelOutDirectory, ok := trimmedOutputRootDirectory.directories[model_starlark.ComponentBazelOut]; ok {
					for configurationName, configurationDirectory := range bazelOutDirectory.directories {
						if binDirectory, ok := configurationDirectory.directories[model_starlark.ComponentBin]; ok {
							if configurationExternalDirectory, ok := binDirectory.directories[model_starlark.ComponentExternal]; ok {
								if err := externalDirectory.mergeDirectory(configurationExternalDirectory, loadOptions); err != nil {
									return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to merge outputs of configuration %#v: %w", configurationName.String(), err)
								}
							}
						}
					}
				}

				// TODO: We still need to repair
				// symbolic links that point to source
				// files or files belonging to different
				// configurations.

				return createFileRootFromChangeTrackingDirectory(
					ctx,
					e,
					directoryReaders.DirectoryEntries,
					directoryCreationParameters,
					externalDirectory,
				)
			default:
				return PatchedFileRootValue[TMetadata]{}, errors.New("unknown directory layout")
			}

		case model_analysis_pb.TargetOutputDefinition_ExpandTemplate_case:
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			fileCreationParameters, gotFileCreationParameters := e.GetFileCreationParametersObject(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
			fileReader, gotFileReader := e.GetFileAccessParametersObject(&model_analysis_pb.FileAccessParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters || !gotFileCreationParameters || !gotFileReader {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			// Look up template file.
			templateFileProperties, err := getStarlarkFileProperties(ctx, e, model_core.Nested(output, source.GetExpandTemplate().GetTemplate()))
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to file properties of template: %w", err)
			}
			templateContentsEntry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(templateFileProperties, templateFileProperties.Message.GetContents()))
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Create search and replacer for performing substitutions.
			substitutions := source.GetExpandTemplate().GetSubstitutions()
			needles := make([][]byte, 0, substitutions.Len())
			replacements := make([][]byte, 0, substitutions.Len())
			var thread *eval.Thread
			for substitution := range substitutions.Values() {
				var replacement []byte
				switch substitution.WhichValue() {
				case model_analysis_pb.TargetOutputDefinition_ExpandTemplate_Substitution_Replacement_case:
					replacement = substitution.GetReplacement()
				case model_analysis_pb.TargetOutputDefinition_ExpandTemplate_Substitution_Joined_case:
					joined := substitution.GetJoined()
					if joined.WhichStyle() != model_analysis_pb.Args_Add_Joined_case || joined.HasStartWith() {
						return PatchedFileRootValue[TMetadata]{}, errors.New("invalid joined template substitution")
					}
					if thread == nil {
						builtins := e.GetBuiltinsModuleNamesValue(&model_analysis_pb.BuiltinsModuleNames_KeyBuilder{})
						encoders, gotEncoders := getStarlarkValueEncoders(e)
						if !builtins.IsSet() || !gotEncoders {
							return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
						}
						thread, err = c.newStarlarkThread(ctx, e, encoders, builtins.Message.GetBuiltinsModuleNames().ToSlice())
						if err != nil {
							return PatchedFileRootValue[TMetadata]{}, err
						}
					}
					if err := expandArgsAdd[TReference, TMetadata](nil, thread, model_core.Nested(output, joined), func(value string) error {
						replacement = []byte(value)
						return nil
					}); err != nil {
						return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to compute substitution %q: %w", substitution.GetNeedle(), err)
					}
				default:
					return PatchedFileRootValue[TMetadata]{}, errors.New("unknown template substitution kind")
				}
				needles = append(needles, substitution.GetNeedle())
				replacements = append(replacements, replacement)
			}
			searchAndReplacer, err := search.NewMultiSearchAndReplacer(needles)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid substitution keys: %w", err)
			}

			// Perform substitutions and create a new Merkle tree
			// for the resulting output file.
			pipeReader, pipeWriter := io.Pipe()
			var outputFileContents model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata]
			group, groupCtx := errgroup.WithContext(ctx)
			group.Go(func() error {
				err := searchAndReplacer.SearchAndReplace(
					pipeWriter,
					bufio.NewReader(fileReader.FileOpenRead(groupCtx, templateContentsEntry, 0)),
					replacements,
				)
				pipeWriter.CloseWithError(err)
				return err
			})
			group.Go(func() error {
				var err error
				outputFileContents, err = model_filesystem.CreateFileMerkleTree(
					groupCtx,
					fileCreationParameters,
					fileCreationParameters.NewChunkingReader(pipeReader),
					model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
				)
				pipeReader.CloseWithError(err)
				return err
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			components, err := getPackageOutputDirectoryComponents(model_core.Nested(variant, variant.Message.GetConfigurationReference()), fileLabel.GetCanonicalPackage(), key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Place the output file in a directory structure.
			var createdDirectory model_filesystem.CreatedDirectory[TMetadata]
			group, groupCtx = errgroup.WithContext(ctx)
			group.Go(func() error {
				return model_filesystem.CreateDirectoryMerkleTree(
					groupCtx,
					semaphore.NewWeighted(1),
					group,
					directoryCreationParameters,
					&singleFileDirectory[TMetadata, TMetadata]{
						components:   append(components, fileLabel.GetTargetName().ToComponents()...),
						isExecutable: source.GetExpandTemplate().GetIsExecutable(),
						file:         model_filesystem.NewSimpleCapturableFile(outputFileContents),
					},
					model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
					&createdDirectory,
				)
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		case model_analysis_pb.TargetOutputDefinition_StaticPackageDirectory_case:
			// Output file was already computed during configuration.
			// For example by calling ctx.actions.write() or
			// ctx.actions.symlink(target_path=...).
			//
			// Wrap the package directory to make it an input root.
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}

			components, err := getPackageOutputDirectoryComponents(model_core.Nested(variant, variant.Message.GetConfigurationReference()), fileLabel.GetCanonicalPackage(), key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			staticDirectory, err := model_filesystem.NewCreatedDirectoryFromView(model_core.Nested(output, source.GetStaticPackageDirectory().GetElements()), e)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			var createdDirectory model_filesystem.CreatedDirectory[TMetadata]
			group, groupCtx := errgroup.WithContext(ctx)
			group.Go(func() error {
				return model_filesystem.CreateDirectoryMerkleTree(
					groupCtx,
					semaphore.NewWeighted(1),
					group,
					directoryCreationParameters,
					&pathPrependingDirectory[TMetadata, TMetadata]{
						components: components,
						directory:  staticDirectory,
					},
					model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
					&createdDirectory,
				)
			})
			if err := group.Wait(); err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		case model_analysis_pb.TargetOutputDefinition_Symlink_case:
			// Symlink to another file. Obtain the root of
			// the target and add a symlink to it.
			directoryCreationParameters, gotDirectoryCreationParameters := e.GetDirectoryCreationParametersObject(&model_analysis_pb.DirectoryCreationParameters_KeyBuilder{})
			directoryReaders, gotDirectoryReaders := e.GetDirectoryAccessParametersObject(&model_analysis_pb.DirectoryAccessParameters_KeyBuilder{})
			if !gotDirectoryCreationParameters || !gotDirectoryReaders {
				return PatchedFileRootValue[TMetadata]{}, evaluation.ErrMissingDependency
			}
			symlinkTargetFile := model_core.Nested(output, source.GetSymlink().GetTarget())
			targetRootDirectory, err := getFileRootDirectory(ctx, e, directoryReaders.DirectoryEntries, symlinkTargetFile, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			symlinkPath, err := fileGetPathInDirectoryLayout(f, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}

			// Validate the type and properties of the target file.
			targetPath, err := fileGetPathInDirectoryLayout(symlinkTargetFile, key.Message.GetDirectoryLayout())
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			targetFileProperties, targetIsFile, err := targetRootDirectory.resolveFile(ctx, directoryReaders.DirectoryEntries)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			switch o.GetType() {
			case model_starlark_pb.File_Owner_FILE:
				if !targetIsFile {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("path %#v resolves to a directory, while a file was expected", targetPath)
				}
				if source.GetSymlink().GetIsExecutable() && !targetFileProperties.Message.GetIsExecutable() {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("file at path %#v is not executable, even though it should be", targetPath)
				}
			case model_starlark_pb.File_Owner_DIRECTORY:
				if targetIsFile {
					return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("path %#v resolves to a file, while a directory was expected", targetPath)
				}
			default:
				return PatchedFileRootValue[TMetadata]{}, errors.New("unknown file type")
			}

			symlinkForwardPath, err := parseForwardPath(symlinkPath, path.NewRelativeScopeWalker)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid symlink path %#v: %w", symlinkPath, err)
			}
			targetForwardPath, err := parseForwardPath(targetPath, path.NewRelativeScopeWalker)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("invalid symlink target path %#v: %w", targetPath, err)
			}

			// Return a file root containing both the target
			// and the symlink.
			var rootDirectory model_filesystem.MergedDirectory[TReference]
			targetRootDirectory.mergeInto(&rootDirectory)
			symlinkResolver := mergedDirectoryResolver[TReference]{
				directory: &rootDirectory,
			}
			if err := path.Resolve(
				symlinkForwardPath,
				path.NewRelativeScopeWalker(&symlinkResolver),
			); err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("cannot resolve %#v: %w", symlinkPath, err)
			}
			if symlinkResolver.terminalName == nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("%#v does not resolve to a file", symlinkPath)
			}

			// Make the target of the symlink relative to
			// the directory in which it is contained. As
			// the path resolved to a file, it consists of
			// at least one component.
			symlinkComponents := symlinkForwardPath.ToList()
			relativeTargetPath := targetForwardPath.RelativeToReversible(path.NewForwardPath(symlinkComponents[:len(symlinkComponents)-1]...))
			if err := symlinkResolver.directory.AddSymlink(*symlinkResolver.terminalName, relativeTargetPath); err != nil {
				return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("failed to create symlink at %#v: %w", symlinkPath, err)
			}

			createdRootDirectory, err := model_filesystem.CreateMergedDirectory(
				ctx,
				directoryReaders.DirectoryEntries,
				directoryCreationParameters,
				e,
				model_filesystem.MergeConflictPolicyError,
				&rootDirectory,
			)
			if err != nil {
				return PatchedFileRootValue[TMetadata]{}, err
			}
			patcher := model_core.NewReferencePatcher[TMetadata]()
			value := &model_analysis_pb.FileRoot_ValueBuilder{}
			model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
			return model_core.NewPatchedMessage(value, patcher), nil
		default:
			return PatchedFileRootValue[TMetadata]{}, errors.New("unknown output source type")
		}
	}

	// Source files are not processed by FileRoot, as their file
	// roots can be obtained from SourceTree directly.
	return PatchedFileRootValue[TMetadata]{}, fmt.Errorf("file %#v is a source file, which should be obtained through SourceTree", fileLabel.String())
}

func createFileRootFromChangeTrackingDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	e FileRootEnvironment[TReference, TMetadata],
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	directoryCreationParameters *model_filesystem.DirectoryCreationParameters,
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
) (PatchedFileRootValue[TMetadata], error) {
	group, groupCtx := errgroup.WithContext(ctx)
	var createdRootDirectory model_filesystem.CreatedDirectory[TMetadata]
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree[TMetadata, TMetadata](
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			directoryCreationParameters,
			&capturableChangeTrackingDirectory[TReference, TMetadata]{
				options: &capturableChangeTrackingDirectoryOptions[TReference, TMetadata]{
					context:                ctx,
					directoryEntriesReader: directoryEntriesReader,
					objectCapturer:         e,
				},
				directory: rootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer[TMetadata](e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return PatchedFileRootValue[TMetadata]{}, err
	}

	patcher := model_core.NewReferencePatcher[TMetadata]()
	value := &model_analysis_pb.FileRoot_ValueBuilder{}
	model_filesystem.SetCreatedDirectoryEntries(&createdRootDirectory, patcher, value.SetRootDirectory)
	return model_core.NewPatchedMessage(value, patcher), nil
}

type pathPrependingDirectory[TDirectory, TFile model_core.ReferenceMetadata] struct {
	components []path.Component
	directory  *model_filesystem.CreatedDirectory[TDirectory]
}

func (pathPrependingDirectory[TDirectory, TFile]) Close() error {
	return nil
}

func (d *pathPrependingDirectory[TDirectory, TFile]) ReadDir() ([]filesystem.FileInfo, error) {
	return []filesystem.FileInfo{
		filesystem.NewFileInfo(d.components[0], filesystem.FileTypeDirectory, false),
	}, nil
}

func (pathPrependingDirectory[TDirectory, TFile]) Readlink(name path.Component) (path.Parser, error) {
	panic("path prepending directory never contains symlinks")
}

func (d *pathPrependingDirectory[TDirectory, TFile]) EnterCapturableDirectory(name path.Component) (*model_filesystem.CreatedDirectory[TDirectory], model_filesystem.CapturableDirectory[TDirectory, TFile], error) {
	if len(d.components) > 1 {
		return nil, &pathPrependingDirectory[TDirectory, TFile]{
			components: d.components[1:],
			directory:  d.directory,
		}, nil
	}
	return d.directory, nil, nil
}

func (pathPrependingDirectory[TDirectory, TFile]) OpenForFileMerkleTreeCreation(name path.Component) (model_filesystem.CapturableFile[TFile], error) {
	panic("path prepending directory never contains regular files")
}

// FileRootEnvironmentForTesting is used to generate mocks for unit
// testing BaseComputer.
type FileRootEnvironmentForTesting FileRootEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]
