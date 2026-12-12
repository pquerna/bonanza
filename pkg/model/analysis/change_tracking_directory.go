package analysis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

type changeTrackingDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// If set, the directory has not been accessed, and its contents
	// are still identical to the original version. If not set, the
	// directory has been accessed and potentially modified,
	// requiring it to be recomputed and uploaded once again.
	unmodifiedDirectory unmodifiedDirectory[TReference]

	directories map[path.Component]*changeTrackingDirectory[TReference, TMetadata]
	files       map[path.Component]*changeTrackingFile[TReference, TMetadata]
	symlinks    map[path.Component]path.Parser
}

func (d *changeTrackingDirectory[TReference, TMetadata]) maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels uint32) bool {
	return d.unmodifiedDirectory.maximumSymlinkEscapementLevelsAtMost(maximumEscapementLevels)
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setContents(contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	d.files = map[path.Component]*changeTrackingFile[TReference, TMetadata]{}
	d.symlinks = map[path.Component]path.Parser{}
	d.directories = map[path.Component]*changeTrackingDirectory[TReference, TMetadata]{}
	return forEachDirectoryNode(
		options.context,
		options.directoryEntriesReader,
		contents,
		func(name path.Component, node model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference], directoryIndex int) error {
			switch node.Message.WhichKind() {
			case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
				d.setDirectorySimple(name, &changeTrackingDirectory[TReference, TMetadata]{
					unmodifiedDirectory: newUnmodifiedDirectoryFromChild(contents, directoryIndex),
				})
			case model_filesystem_pb.DirectoryLeaf_Node_File_case:
				f, err := newChangeTrackingFileFromFileProperties[TReference, TMetadata](model_core.Nested(node, node.Message.GetFile()))
				if err != nil {
					return fmt.Errorf("file %#v: %w", name.String(), err)
				}
				d.files[name] = f
			case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
				d.symlinks[name] = path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget())
			default:
				return fmt.Errorf("node %#v has an unknown type", name.String())
			}
			return nil
		},
	)
}

// forEachDirectoryNode invokes a callback for each file, symbolic link
// and subdirectory contained in a directory. For subdirectories, the
// index of the subdirectory is provided, which may be used to obtain
// its contents.
func forEachDirectoryNode[TReference any](
	ctx context.Context,
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]],
	contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference],
	callback func(name path.Component, node model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference], directoryIndex int) error,
) error {
	var errIter error
	directoryIndex := 0
	for node := range model_filesystem.DirectoryAllNodes(ctx, directoryEntriesReader, contents, &errIter) {
		name, ok := path.NewComponent(node.Message.GetName())
		if !ok {
			return fmt.Errorf("node %#v has an invalid name", node.Message.GetName())
		}
		currentDirectoryIndex := -1
		if node.Message.GetDirectory().IsSet() {
			currentDirectoryIndex = directoryIndex
			directoryIndex++
		}
		if err := callback(name, node, currentDirectoryIndex); err != nil {
			return err
		}
	}
	return errIter
}

// mergeDirectoryMessage recursively merges the contents of a given
// directory message into an already existing changeTrackingDirectory.
// Files and symbolic links that exist in both directories must be
// identical. Any conflicts will cause merging to fail.
func (d *changeTrackingDirectory[TReference, TMetadata]) mergeDirectoryMessage(directoryMessage unmodifiedDirectory[TReference], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	return d.mergeDirectoryMessageAtPath(nil, directoryMessage, options)
}

func (d *changeTrackingDirectory[TReference, TMetadata]) mergeDirectoryMessageAtPath(dPath *path.Trace, directoryMessage unmodifiedDirectory[TReference], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	// There is no need to perform any merging if both directories
	// are backed by the same message.
	if !d.unmodifiedDirectory.IsSet() || !d.unmodifiedDirectory.isEqualTo(&directoryMessage) {
		directoryContents, err := directoryMessage.load(options.context, options.directoryEntriesReader)
		if err != nil {
			return err
		}
		if err := d.mergeContentsAtPath(dPath, directoryContents, options); err != nil {
			return err
		}
	}
	return nil
}

func (d *changeTrackingDirectory[TReference, TMetadata]) mergeContentsAtPath(dPath *path.Trace, contents model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], TReference], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	if err := d.maybeLoadContents(options); err != nil {
		return err
	}

	return forEachDirectoryNode(
		options.context,
		options.directoryEntriesReader,
		contents,
		func(name path.Component, node model_core.Message[model_filesystem_pb.DirectoryLeaf_NodeView, TReference], directoryIndex int) error {
			childPath := dPath.Append(name)
			switch node.Message.WhichKind() {
			case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
				newDirectory := newUnmodifiedDirectoryFromChild(contents, directoryIndex)
				if _, ok := d.files[name]; ok {
					return fmt.Errorf("directory %#v conflicts with an existing file", childPath.GetUNIXString())
				} else if _, ok := d.symlinks[name]; ok {
					return fmt.Errorf("directory %#v conflicts with an existing symbolic link", childPath.GetUNIXString())
				} else if child, ok := d.directories[name]; ok {
					// Recurse into the already existing
					// directory to merge their contents.
					return child.mergeDirectoryMessageAtPath(childPath, newDirectory, options)
				}
				d.setDirectorySimple(name, &changeTrackingDirectory[TReference, TMetadata]{
					unmodifiedDirectory: newDirectory,
				})
				return nil
			case model_filesystem_pb.DirectoryLeaf_Node_File_case:
				f, err := newChangeTrackingFileFromFileProperties[TReference, TMetadata](model_core.Nested(node, node.Message.GetFile()))
				if err != nil {
					return fmt.Errorf("file %#v: %w", childPath.GetUNIXString(), err)
				}
				return d.mergeFile(dPath, name, f)
			case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
				return d.mergeSymlink(dPath, name, path.UNIXFormat.NewParser(node.Message.GetSymlink().GetTarget()))
			default:
				return fmt.Errorf("node %#v has an unknown type", childPath.GetUNIXString())
			}
		},
	)
}

// mergeDirectory recursively merges the contents of a given
// changeTrackingDirectory into an already existing one. Files and
// symbolic links that exist in both directories must be identical. Any
// conflicts will cause merging to fail.
func (d *changeTrackingDirectory[TReference, TMetadata]) mergeDirectory(other *changeTrackingDirectory[TReference, TMetadata], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	return d.mergeDirectoryAtPath(nil, other, options)
}

func (d *changeTrackingDirectory[TReference, TMetadata]) mergeDirectoryAtPath(dPath *path.Trace, other *changeTrackingDirectory[TReference, TMetadata], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	if other.unmodifiedDirectory.IsSet() {
		return d.mergeDirectoryMessageAtPath(dPath, other.unmodifiedDirectory, options)
	}

	if err := d.maybeLoadContents(options); err != nil {
		return err
	}
	if err := other.maybeLoadContents(options); err != nil {
		return err
	}

	for name, f := range other.files {
		if err := d.mergeFile(dPath, name, f); err != nil {
			return err
		}
	}
	for name, target := range other.symlinks {
		if err := d.mergeSymlink(dPath, name, target); err != nil {
			return err
		}
	}
	for name, otherChild := range other.directories {
		childPath := dPath.Append(name)
		if _, ok := d.files[name]; ok {
			return fmt.Errorf("directory %#v conflicts with an existing file", childPath.GetUNIXString())
		} else if _, ok := d.symlinks[name]; ok {
			return fmt.Errorf("directory %#v conflicts with an existing symbolic link", childPath.GetUNIXString())
		} else if child, ok := d.directories[name]; ok {
			// Recurse into the already existing directory
			// to merge their contents.
			if err := child.mergeDirectoryAtPath(childPath, otherChild, options); err != nil {
				return err
			}
		} else {
			d.setDirectorySimple(name, otherChild)
		}
	}
	return nil
}

// mergeFile adds a file to a directory whose contents have already
// been loaded. If a file with the same name already exists, it must be
// identical.
func (d *changeTrackingDirectory[TReference, TMetadata]) mergeFile(dPath *path.Trace, name path.Component, f *changeTrackingFile[TReference, TMetadata]) error {
	if existingFile, ok := d.files[name]; ok {
		if !existingFile.isEqualTo(f) {
			return fmt.Errorf("file %#v conflicts with an existing file with different contents", dPath.Append(name).GetUNIXString())
		}
	} else if _, ok := d.symlinks[name]; ok {
		return fmt.Errorf("file %#v conflicts with an existing symbolic link", dPath.Append(name).GetUNIXString())
	} else if _, ok := d.directories[name]; ok {
		return fmt.Errorf("file %#v conflicts with an existing directory", dPath.Append(name).GetUNIXString())
	} else {
		d.setFileSimple(name, f)
	}
	return nil
}

// mergeSymlink adds a symbolic link to a directory whose contents have
// already been loaded. If a symbolic link with the same name already
// exists, it must have the same target.
func (d *changeTrackingDirectory[TReference, TMetadata]) mergeSymlink(dPath *path.Trace, name path.Component, target path.Parser) error {
	if _, ok := d.files[name]; ok {
		return fmt.Errorf("symbolic link %#v conflicts with an existing file", dPath.Append(name).GetUNIXString())
	} else if existingTarget, ok := d.symlinks[name]; ok {
		equal, err := symlinkTargetsEqual(existingTarget, target)
		if err != nil {
			return fmt.Errorf("symbolic link %#v: %w", dPath.Append(name).GetUNIXString(), err)
		}
		if !equal {
			return fmt.Errorf("symbolic link %#v conflicts with an existing symbolic link with a different target", dPath.Append(name).GetUNIXString())
		}
	} else if _, ok := d.directories[name]; ok {
		return fmt.Errorf("symbolic link %#v conflicts with an existing directory", dPath.Append(name).GetUNIXString())
	} else {
		d.setSymlinkSimple(name, target)
	}
	return nil
}

// getSymlinkTargetString converts the target of a symbolic link to a
// normalized string, so that targets can be compared.
func getSymlinkTargetString(target path.Parser) (string, error) {
	targetPath, scopeWalker := path.EmptyBuilder.Join(path.VoidScopeWalker)
	if err := path.Resolve(target, scopeWalker); err != nil {
		return "", fmt.Errorf("invalid target: %w", err)
	}
	return targetPath.GetUNIXString(), nil
}

// symlinkTargetsEqual returns whether the targets of two symbolic
// links are equal.
func symlinkTargetsEqual(target1, target2 path.Parser) (bool, error) {
	target1String, err := getSymlinkTargetString(target1)
	if err != nil {
		return false, err
	}
	target2String, err := getSymlinkTargetString(target2)
	if err != nil {
		return false, err
	}
	return target1String == target2String, nil
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setDirectorySimple(name path.Component, child *changeTrackingDirectory[TReference, TMetadata]) {
	if d.directories == nil {
		d.directories = map[path.Component]*changeTrackingDirectory[TReference, TMetadata]{}
	}
	d.directories[name] = child
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setDirectory(loadOptions *changeTrackingDirectoryLoadOptions[TReference], name path.Component, f *changeTrackingDirectory[TReference, TMetadata]) error {
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}

	d.setDirectorySimple(name, f)
	delete(d.files, name)
	delete(d.symlinks, name)
	return nil
}

func (d *changeTrackingDirectory[TReference, TMetadata]) getOrCreateDirectory(name path.Component) (*changeTrackingDirectory[TReference, TMetadata], error) {
	dChild, ok := d.directories[name]
	if !ok {
		if _, ok := d.files[name]; ok {
			return nil, errors.New("a file with this name already exists")
		}
		if _, ok := d.symlinks[name]; ok {
			return nil, errors.New("a symbolic link with this name already exists")
		}
		dChild = &changeTrackingDirectory[TReference, TMetadata]{}
		d.setDirectorySimple(name, dChild)
	}
	return dChild, nil
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setFileSimple(name path.Component, f *changeTrackingFile[TReference, TMetadata]) {
	if d.files == nil {
		d.files = map[path.Component]*changeTrackingFile[TReference, TMetadata]{}
	}
	d.files[name] = f
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setFile(loadOptions *changeTrackingDirectoryLoadOptions[TReference], name path.Component, f *changeTrackingFile[TReference, TMetadata]) error {
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}

	d.setFileSimple(name, f)
	delete(d.directories, name)
	delete(d.symlinks, name)
	return nil
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setSymlinkSimple(name path.Component, target path.Parser) {
	if d.symlinks == nil {
		d.symlinks = map[path.Component]path.Parser{}
	}
	d.symlinks[name] = target
}

func (d *changeTrackingDirectory[TReference, TMetadata]) setSymlink(loadOptions *changeTrackingDirectoryLoadOptions[TReference], name path.Component, target path.Parser) error {
	if err := d.maybeLoadContents(loadOptions); err != nil {
		return err
	}

	d.setSymlinkSimple(name, target)
	delete(d.directories, name)
	delete(d.files, name)
	return nil
}

// overlayDirectory recursively copies the contents of a given
// changeTrackingDirectory into an already existing one. Unlike
// mergeDirectory(), files, symbolic links and directories that already
// exist are replaced, except if both sides are directories, in which
// case their contents are overlaid recursively. This matches the
// behavior of extracting an archive into an existing directory.
func (d *changeTrackingDirectory[TReference, TMetadata]) overlayDirectory(other *changeTrackingDirectory[TReference, TMetadata], options *changeTrackingDirectoryLoadOptions[TReference]) error {
	if err := d.maybeLoadContents(options); err != nil {
		return err
	}
	if err := other.maybeLoadContents(options); err != nil {
		return err
	}
	for name, f := range other.files {
		if err := d.setFile(options, name, f); err != nil {
			return err
		}
	}
	for name, target := range other.symlinks {
		if err := d.setSymlink(options, name, target); err != nil {
			return err
		}
	}
	for name, otherChild := range other.directories {
		if child, ok := d.directories[name]; ok {
			if err := child.overlayDirectory(otherChild, options); err != nil {
				return err
			}
		} else if err := d.setDirectory(options, name, otherChild); err != nil {
			return err
		}
	}
	return nil
}

type changeTrackingDirectoryLoadOptions[TReference any] struct {
	context                context.Context
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
}

func (d *changeTrackingDirectory[TReference, TMetadata]) maybeLoadContents(options *changeTrackingDirectoryLoadOptions[TReference]) error {
	if directory := d.unmodifiedDirectory; directory.IsSet() {
		// Directory has not been accessed before. Load it from
		// storage and ingest its contents.
		contents, err := directory.load(options.context, options.directoryEntriesReader)
		if err != nil {
			return err
		}
		d.unmodifiedDirectory.Clear()
		if err := d.setContents(contents, options); err != nil {
			return err
		}
	}
	return nil
}

type changeTrackingFile[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	isExecutable bool
	contents     changeTrackingFileContents[TReference, TMetadata]
}

func newChangeTrackingFileFromFileProperties[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](m model_core.Message[model_filesystem_pb.FilePropertiesView, TReference]) (*changeTrackingFile[TReference, TMetadata], error) {
	if !m.Message.IsSet() {
		return nil, errors.New("file has no properties")
	}
	return &changeTrackingFile[TReference, TMetadata]{
		isExecutable: m.Message.GetIsExecutable(),
		contents: unmodifiedFileContents[TReference, TMetadata]{
			contents: model_core.Nested(m, m.Message.GetContents()),
		},
	}, nil
}

// isEqualTo returns whether two files are identical, meaning that
// they can be merged into the same directory without conflicting.
//
// Files whose contents are stored in storage are compared by their
// contents' references. Files whose contents were modified locally
// (e.g., by applying patches) are only considered equal to themselves,
// as comparing them would require reading their contents.
func (f *changeTrackingFile[TReference, TMetadata]) isEqualTo(other *changeTrackingFile[TReference, TMetadata]) bool {
	if f == other {
		return true
	}
	if f.isExecutable != other.isExecutable {
		return false
	}
	switch contents := f.contents.(type) {
	case unmodifiedFileContents[TReference, TMetadata]:
		otherContents, ok := other.contents.(unmodifiedFileContents[TReference, TMetadata])
		if !ok {
			return false
		}
		if !contents.contents.Message.IsSet() || !otherContents.contents.Message.IsSet() {
			// Empty files don't have any contents.
			return !contents.contents.Message.IsSet() && !otherContents.contents.Message.IsSet()
		}
		return model_core.ViewsEqual(contents.contents, otherContents.contents)
	default:
		return false
	}
}

type changeTrackingFileContents[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] interface {
	createFileMerkleTree(ctx context.Context, options *capturableChangeTrackingDirectoryOptions[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error)
	openRead(ctx context.Context, fileReader *model_filesystem.FileReader[TReference], patchedFiles io.ReaderAt) (io.Reader, error)
}

type unmodifiedFileContents[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	contents model_core.Message[model_filesystem_pb.FileContentsView, TReference]
}

func (fc unmodifiedFileContents[TReference, TMetadata]) createFileMerkleTree(ctx context.Context, options *capturableChangeTrackingDirectoryOptions[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	return model_core.Patch(options.objectCapturer, fc.contents), nil
}

func (fc unmodifiedFileContents[TReference, TMetadata]) openRead(ctx context.Context, fileReader *model_filesystem.FileReader[TReference], patchedFiles io.ReaderAt) (io.Reader, error) {
	entry, err := model_filesystem.NewFileContentsEntry(fc.contents)
	if err != nil {
		return nil, err
	}
	return fileReader.FileOpenRead(ctx, entry, 0), nil
}

type patchedFileContents[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	offsetBytes int64
	sizeBytes   int64
}

func (fc patchedFileContents[TReference, TMetadata]) createFileMerkleTree(ctx context.Context, options *capturableChangeTrackingDirectoryOptions[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	contents, err := model_filesystem.CreateFileMerkleTree(
		ctx,
		options.fileCreationParameters,
		options.fileCreationParameters.NewChunkingReader(io.NewSectionReader(options.patchedFiles, fc.offsetBytes, fc.sizeBytes)),
		options.fileMerkleTreeCapturer,
	)
	return contents, err
}

func (fc patchedFileContents[TReference, TMetadata]) openRead(ctx context.Context, fileReader *model_filesystem.FileReader[TReference], patchedFiles io.ReaderAt) (io.Reader, error) {
	return io.NewSectionReader(patchedFiles, fc.offsetBytes, fc.sizeBytes), nil
}

type changeTrackingDirectoryResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	loadOptions *changeTrackingDirectoryLoadOptions[TReference]

	stack    util.NonEmptyStack[*changeTrackingDirectory[TReference, TMetadata]]
	gotScope bool
}

func (r *changeTrackingDirectoryResolver[TReference, TMetadata]) OnAbsolute() (path.ComponentWalker, error) {
	r.stack.PopAll()
	r.gotScope = true
	return r, nil
}

func (r *changeTrackingDirectoryResolver[TReference, TMetadata]) OnRelative() (path.ComponentWalker, error) {
	r.gotScope = true
	return r, nil
}

func (changeTrackingDirectoryResolver[TReference, TMetadata]) OnDriveLetter(driveLetter rune) (path.ComponentWalker, error) {
	return nil, errors.New("drive letters are not supported")
}

func (changeTrackingDirectoryResolver[TReference, TMetadata]) OnShare(server, share string) (path.ComponentWalker, error) {
	return nil, errors.New("shares are not supported")
}

func (r *changeTrackingDirectoryResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	d := r.stack.Peek()
	if err := d.maybeLoadContents(r.loadOptions); err != nil {
		return nil, err
	}
	if dChild, ok := d.directories[name]; ok {
		r.stack.Push(dChild)
		return path.GotDirectory{
			Child:        r,
			IsReversible: true,
		}, nil
	}
	return nil, errDirectoryDoesNotExist
}

func (r *changeTrackingDirectoryResolver[TReference, TMetadata]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	return path.OnTerminalViaOnDirectory(r, name)
}

func (r *changeTrackingDirectoryResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errors.New("path resolves to a location above the root directory")
	}
	return r, nil
}

type capturableChangeTrackingDirectoryOptions[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	context                context.Context
	directoryEntriesReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]]
	fileCreationParameters *model_filesystem.FileCreationParameters
	fileMerkleTreeCapturer model_filesystem.FileMerkleTreeCapturer[TMetadata]
	patchedFiles           io.ReaderAt
	objectCapturer         model_core.ExistingObjectCapturer[TReference, TMetadata]
}

type capturableChangeTrackingDirectory[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	options   *capturableChangeTrackingDirectoryOptions[TReference, TMetadata]
	directory *changeTrackingDirectory[TReference, TMetadata]
}

func (capturableChangeTrackingDirectory[TReference, TMetadata]) Close() error {
	return nil
}

func (cd *capturableChangeTrackingDirectory[TReference, TMetadata]) EnterCapturableDirectory(name path.Component) (*model_filesystem.CreatedDirectory[TMetadata], model_filesystem.CapturableDirectory[TMetadata, TMetadata], error) {
	dChild, ok := cd.directory.directories[name]
	if !ok {
		panic("attempted to enter non-existent directory")
	}
	if directory := dChild.unmodifiedDirectory; directory.IsSet() {
		// Directory has not been modified. Load the copy from
		// storage, so that it may potentially be inlined into
		// the parent directory.
		contents, err := directory.load(cd.options.context, cd.options.directoryEntriesReader)
		if err != nil {
			return nil, nil, err
		}
		// TODO: This ends up recomputing
		// MaximumSymlinkEscapementLevels, which may be readily
		// available if this was a reference. Should we add a
		// utility function to model_filesystem to prevent this?
		createdDirectory, err := model_filesystem.NewCreatedDirectoryFromView(contents, cd.options.objectCapturer)
		return createdDirectory, nil, err
	}

	// Directory contains one or more changes. Recurse into it.
	return nil,
		&capturableChangeTrackingDirectory[TReference, TMetadata]{
			options:   cd.options,
			directory: dChild,
		},
		nil
}

func (cd *capturableChangeTrackingDirectory[TReference, TMetadata]) OpenForFileMerkleTreeCreation(name path.Component) (model_filesystem.CapturableFile[TMetadata], error) {
	file, ok := cd.directory.files[name]
	if !ok {
		panic("attempted to enter non-existent file")
	}
	return &capturableChangeTrackingFile[TReference, TMetadata]{
		options:  cd.options,
		contents: file.contents,
	}, nil
}

func (cd *capturableChangeTrackingDirectory[TReference, TMetadata]) ReadDir() ([]filesystem.FileInfo, error) {
	return cd.directory.readDir(&changeTrackingDirectoryLoadOptions[TReference]{
		context:                cd.options.context,
		directoryEntriesReader: cd.options.directoryEntriesReader,
	})
}

func (d *changeTrackingDirectory[TReference, TMetadata]) readDir(options *changeTrackingDirectoryLoadOptions[TReference]) ([]filesystem.FileInfo, error) {
	if err := d.maybeLoadContents(options); err != nil {
		return nil, err
	}

	infos := make(filesystem.FileInfoList, 0, len(d.directories)+len(d.files)+len(d.symlinks))
	for name := range d.directories {
		infos = append(infos, filesystem.NewFileInfo(name, filesystem.FileTypeDirectory, false))
	}
	for name, file := range d.files {
		infos = append(infos, filesystem.NewFileInfo(name, filesystem.FileTypeRegularFile, file.isExecutable))
	}
	for name := range d.symlinks {
		infos = append(infos, filesystem.NewFileInfo(name, filesystem.FileTypeSymlink, false))
	}
	sort.Sort(infos)
	return infos, nil
}

func (cd *capturableChangeTrackingDirectory[TReference, TMetadata]) Readlink(name path.Component) (path.Parser, error) {
	target, ok := cd.directory.symlinks[name]
	if !ok {
		panic("attempted to read non-existent symbolic link")
	}
	return target, nil
}

type capturableChangeTrackingFile[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	options  *capturableChangeTrackingDirectoryOptions[TReference, TMetadata]
	contents changeTrackingFileContents[TReference, TMetadata]
}

func (cf *capturableChangeTrackingFile[TReference, TMetadata]) CreateFileMerkleTree(ctx context.Context) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.FileContentsView], TMetadata], error) {
	return cf.contents.createFileMerkleTree(ctx, cf.options)
}

func (capturableChangeTrackingFile[TReference, TMetadata]) Discard() {}

type changeTrackingDirectoryExistingFileResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	path.TerminalNameTrackingComponentWalker

	loadOptions *changeTrackingDirectoryLoadOptions[TReference]
	stack       util.NonEmptyStack[*changeTrackingDirectory[TReference, TMetadata]]
	gotScope    bool
}

func (r *changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnAbsolute() (path.ComponentWalker, error) {
	r.stack.PopAll()
	r.gotScope = true
	return r, nil
}

func (r *changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnRelative() (path.ComponentWalker, error) {
	r.gotScope = true
	return r, nil
}

func (changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnDriveLetter(driveLetter rune) (path.ComponentWalker, error) {
	return nil, errors.New("drive letters are not supported")
}

func (changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnShare(server, share string) (path.ComponentWalker, error) {
	return nil, errors.New("shares are not supported")
}

var errDirectoryDoesNotExist = errors.New("directory does not exist")

func (r *changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	d := r.stack.Peek()
	if err := d.maybeLoadContents(r.loadOptions); err != nil {
		return nil, err
	}
	if dChild, ok := d.directories[name]; ok {
		r.stack.Push(dChild)
		return path.GotDirectory{
			Child:        r,
			IsReversible: true,
		}, nil
	}
	return nil, errDirectoryDoesNotExist
}

func (r *changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errors.New("path resolves to a location above the root directory")
	}
	return r, nil
}

var errFileDoesNotExist = errors.New("file does not exist")

func (r *changeTrackingDirectoryExistingFileResolver[TReference, TMetadata]) getFile() (*changeTrackingFile[TReference, TMetadata], error) {
	if r.TerminalName == nil {
		return nil, errors.New("path does not resolve to a file")
	}
	d := r.stack.Peek()
	if err := d.maybeLoadContents(r.loadOptions); err != nil {
		return nil, err
	}
	if f, ok := d.files[*r.TerminalName]; ok {
		return f, nil
	}
	return nil, errFileDoesNotExist
}

type changeTrackingDirectoryNewDirectoryResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	loadOptions *changeTrackingDirectoryLoadOptions[TReference]
	stack       util.NonEmptyStack[*changeTrackingDirectory[TReference, TMetadata]]
}

func (r *changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnAbsolute() (path.ComponentWalker, error) {
	r.stack.PopAll()
	return r, nil
}

func (r *changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnRelative() (path.ComponentWalker, error) {
	return r, nil
}

func (changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnDriveLetter(driveLetter rune) (path.ComponentWalker, error) {
	return nil, errors.New("drive letters are not supported")
}

func (changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnShare(server, share string) (path.ComponentWalker, error) {
	return nil, errors.New("shares are not supported")
}

func (r *changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	d := r.stack.Peek()
	if err := d.maybeLoadContents(r.loadOptions); err != nil {
		return nil, err
	}

	dChild, err := d.getOrCreateDirectory(name)
	if err != nil {
		return nil, fmt.Errorf("failed to create directory %#v: %w", name.String(), err)
	}

	r.stack.Push(dChild)
	return path.GotDirectory{
		Child:        r,
		IsReversible: true,
	}, nil
}

func (r *changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnTerminal(name path.Component) (*path.GotSymlink, error) {
	return path.OnTerminalViaOnDirectory(r, name)
}

func (r *changeTrackingDirectoryNewDirectoryResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errors.New("path resolves to a location above the root directory")
	}
	return r, nil
}

type changeTrackingDirectoryNewFileResolver[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	path.TerminalNameTrackingComponentWalker

	loadOptions *changeTrackingDirectoryLoadOptions[TReference]
	stack       util.NonEmptyStack[*changeTrackingDirectory[TReference, TMetadata]]
}

func (r *changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnAbsolute() (path.ComponentWalker, error) {
	r.stack.PopAll()
	return r, nil
}

func (r *changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnRelative() (path.ComponentWalker, error) {
	return r, nil
}

func (changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnDriveLetter(driveLetter rune) (path.ComponentWalker, error) {
	return nil, errors.New("drive letters are not supported")
}

func (changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnShare(server, share string) (path.ComponentWalker, error) {
	return nil, errors.New("drive letters are not supported")
}

func (r *changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnDirectory(name path.Component) (path.GotDirectoryOrSymlink, error) {
	d := r.stack.Peek()
	if err := d.maybeLoadContents(r.loadOptions); err != nil {
		return nil, err
	}

	dChild, err := d.getOrCreateDirectory(name)
	if err != nil {
		return nil, fmt.Errorf("failed to create directory %#v: %w", name.String(), err)
	}

	r.stack.Push(dChild)
	return path.GotDirectory{
		Child:        r,
		IsReversible: true,
	}, nil
}

func (r *changeTrackingDirectoryNewFileResolver[TReference, TMetadata]) OnUp() (path.ComponentWalker, error) {
	if _, ok := r.stack.PopSingle(); !ok {
		return nil, errors.New("path resolves to a location above the root directory")
	}
	return r, nil
}

func (*baseComputer[TReference, TMetadata]) createMerkleTreeFromChangeTrackingDirectory(
	ctx context.Context,
	e model_core.ObjectCapturer[TReference, TMetadata],
	rootDirectory *changeTrackingDirectory[TReference, TMetadata],
	directoryCreationParameters *model_filesystem.DirectoryCreationParameters,
	directoryReaders *DirectoryReaders[TReference],
	fileCreationParameters *model_filesystem.FileCreationParameters,
	patchedFiles io.ReaderAt,
) (model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.DirectoryReferenceView], TMetadata], error) {
	if reference := rootDirectory.unmodifiedDirectory.reference; reference.IsSet() {
		// Directory remained completely unmodified. Simply
		// return the original directory.
		return model_core.Patch(e, reference), nil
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
					fileCreationParameters: fileCreationParameters,
					fileMerkleTreeCapturer: model_filesystem.NewSimpleFileMerkleTreeCapturer(e),
					patchedFiles:           patchedFiles,
					objectCapturer:         e,
				},
				directory: rootDirectory,
			},
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer(e),
			&createdRootDirectory,
		)
	})
	if err := group.Wait(); err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.DirectoryReferenceView], TMetadata]{}, err
	}

	// Store the root directory itself. We don't embed it into the
	// response, as that prevents it from being accessed separately.
	reference, err := createdRootDirectory.CaptureDirectoryReference(ctx, directoryCreationParameters, e)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_filesystem_pb.DirectoryReferenceView], TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(reference.Message.Build(), reference.Patcher), nil
}
