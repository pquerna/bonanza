package analysis_test

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	model_analysis "bonanza.build/pkg/model/analysis"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_parser "bonanza.build/pkg/model/parser"
	model_starlark "bonanza.build/pkg/model/starlark"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"go.uber.org/mock/gomock"
)

func TestRepo(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	compileRepoImpl := func(t *testing.T, source string) (model_core.Message[model_starlark_pb.FunctionView, model_core.CreatedObjectTree], model_core.Message[model_starlark_pb.CompiledProgramView, model_core.CreatedObjectTree]) {
		filename := util.Must(label.NewCanonicalLabel("@@rules+//:repo.bzl"))
		bzlFileBuiltins, _ := model_starlark.GetBuiltins[model_core.CreatedObjectTree, model_core.CreatedObjectTree]()
		f, err := syntax.Parse(filename.String(), []byte(source), syntax.Options{})
		require.NoError(t, err)
		universe := eval.Universe()
		m, err := resolve.File(
			f,
			&resolve.BzlDialect,
			func(name string) bool { _, ok := bzlFileBuiltins[name]; return ok },
			func(name string) bool { _, ok := universe[name]; return ok },
		)
		require.NoError(t, err)
		thread := eval.NewThread(ctx, universe)
		module := eval.NewInMemoryModule(filename.String(), bzlFileBuiltins, nil)
		program := compile.File(f, m)
		require.NoError(t, eval.ExecFile(thread, program, module))

		capturer := createdObjectTreeCapturer{}
		encodingOptions := &model_starlark.ValueEncodingOptions[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			CurrentFilename:          &filename,
			Context:                  ctx,
			ObjectEncoder:            model_encoding.NewChainedDeterministicBinaryEncoder(nil),
			ObjectCapturer:           capturer,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
		}
		encodedFunctionBuilder, err := model_starlark.EncodeFunction(
			thread,
			module.Globals()["_impl"].(eval.Function),
			nil,
			encodingOptions,
		)
		require.NoError(t, err)
		encodedProgramBuilder, err := model_starlark.EncodeCompiledProgram(thread, program, module.Globals(), encodingOptions)
		require.NoError(t, err)
		return model_core.Unpatch(capturer, encodedFunctionBuilder).Decay(), model_core.Unpatch(capturer, model_core.BuildPatched(encodedProgramBuilder)).Decay()
	}

	setupRepoEnvironment := func(t *testing.T, repoName, source string) *MockRepoEnvironmentForTesting {
		implFn, program := compileRepoImpl(t, source)
		e := NewMockRepoEnvironmentForTesting(ctrl)
		capturer := createdObjectTreeCapturer{}

		var resolver model_starlark.PathResolver
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/input_root"), &resolver))

		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetDirectoryCreationParametersObject(gomock.Any()).Return(bct.newDirectoryCreationParameters(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetFileAccessParametersObject(gomock.Any()).Return(bct.newFileReader(), true).AnyTimes()
		e.EXPECT().GetDirectoryAccessParametersObject(gomock.Any()).Return(&model_analysis.DirectoryReaders[model_core.CreatedObjectTree]{
			DirectoryEntries: model_parser.LookupParsedObjectReader(
				bct.parsedObjectPoolIngester,
				model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
			),
		}, true).AnyTimes()
		e.EXPECT().GetStableInputRootPathObject(gomock.Any()).Return(resolver.CurrentPath, true).AnyTimes()
		e.EXPECT().GetRootModuleValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.RootModule_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RootModule_ValueBuilder{}).
				SetRootModuleName("main")),
		)).AnyTimes()
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}),
		)).AnyTimes()
		e.EXPECT().GetModuleExtensionRepoValue(
			eqKey((&model_analysis_pb.ModuleExtensionRepo_KeyBuilder{}).SetCanonicalRepo(repoName)),
		).Return(testMessageBuilderView[model_analysis_pb.ModuleExtensionRepo_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.ModuleExtensionRepo_ValueBuilder{}).
				SetDefinition((&model_starlark_pb.Repo_DefinitionBuilder{}).
					SetRepositoryRuleIdentifier("@@rules+//:repo.bzl%my_repo").
					SetAttrValues((&model_starlark_pb.Struct_FieldsBuilder{}).Build()).Build())),
		))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:repo.bzl%my_repo")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](
			model_core.Nested(implFn, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
				SetGlobal((&model_starlark_pb.ValueBuilder{}).
					SetRepositoryRule((&model_starlark_pb.RepositoryRuleBuilder{}).
						SetDefinition((&model_starlark_pb.RepositoryRule_DefinitionBuilder{}).
							SetImplementation(protorecordtest.EmbedWithSameLinks(implFn.Message)).Build()).Build()).Build())),
		))
		e.EXPECT().GetCompiledBzlFileValue(
			eqKey((&model_analysis_pb.CompiledBzlFile_KeyBuilder{}).SetLabel("@@rules+//:repo.bzl")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](
			model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))),
		)).AnyTimes()
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).DoAndReturn(capturer.ReferenceObject).AnyTimes()
		return e
	}

	readRepoDirectory := func(t *testing.T, value model_analysis.PatchedRepoValue[model_core.CreatedObjectTree]) map[string]string {
		m := model_core.Unpatch(createdObjectTreeCapturer{}, model_core.BuildPatched(value)).Decay()
		directoryReader := model_parser.LookupParsedObjectReader(
			bct.parsedObjectPoolIngester,
			model_parser.NewProtoObjectParser[model_core.CreatedObjectTree, list_pb.ListView[model_filesystem_pb.DirectoryEntryView]](),
		)
		fileReader := bct.newFileReader()
		contents := map[string]string{}

		var walk func(prefix string, directory model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], model_core.CreatedObjectTree])
		walk = func(prefix string, directory model_core.Message[protorecord.RepeatedMessage[model_filesystem_pb.DirectoryEntryView], model_core.CreatedObjectTree]) {
			var errIter error
			for node := range model_filesystem.DirectoryAllNodes(ctx, directoryReader, directory, &errIter) {
				name := prefix + node.Message.GetName()
				switch node.Message.WhichKind() {
				case model_filesystem_pb.DirectoryLeaf_Node_Directory_case:
					contents[name+"/"] = "directory"
				case model_filesystem_pb.DirectoryLeaf_Node_File_case:
					file := node.Message.GetFile()
					entry, err := model_filesystem.NewFileContentsEntry(model_core.Nested(node, file.GetContents()))
					require.NoError(t, err)
					data, err := fileReader.FileReadAll(ctx, entry, 1<<30)
					require.NoError(t, err)
					if file.GetIsExecutable() {
						contents[name] = "executable:" + string(data)
					} else {
						contents[name] = "file:" + string(data)
					}
				case model_filesystem_pb.DirectoryLeaf_Node_Symlink_case:
					contents[name] = "symlink:" + node.Message.GetSymlink().GetTarget()
				}
			}
			require.NoError(t, errIter)

			for node, childDirectory := range model_filesystem.DirectoryAllChildren(ctx, directoryReader, directory, &errIter) {
				walk(prefix+node.Message.GetName()+"/", childDirectory)
			}
			require.NoError(t, errIter)
		}

		rootDir, err := model_filesystem.DirectoryDereference(ctx, directoryReader, model_core.Nested(m, m.Message.GetRootDirectoryReference()))
		require.NoError(t, err)
		walk("", rootDir)
		return contents
	}

	makeFileMerkleTree := func(t *testing.T, data []byte) model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree] {
		capturer := createdObjectTreeCapturer{}
		fc, err := model_filesystem.CreateFileMerkleTree(
			ctx,
			bct.newFileCreationParameters(),
			cdc.NewBytesPeeker(data),
			model_filesystem.NewSimpleFileMerkleTreeCapturer[model_core.CreatedObjectTree](capturer),
		)
		require.NoError(t, err)
		return model_core.Unpatch(capturer, fc).Decay()
	}

	newInMemoryPoolFile := func() filesystem.FileReadWriter {
		var buf []byte
		f := NewMockFileReadWriter(ctrl)
		f.EXPECT().WriteAt(gomock.Any(), gomock.Any()).DoAndReturn(func(p []byte, off int64) (int, error) {
			end := int(off) + len(p)
			if end > len(buf) {
				buf = append(buf, make([]byte, end-len(buf))...)
			}
			copy(buf[off:], p)
			return len(p), nil
		}).AnyTimes()
		f.EXPECT().ReadAt(gomock.Any(), gomock.Any()).DoAndReturn(func(p []byte, off int64) (int, error) {
			if off >= int64(len(buf)) {
				return 0, io.EOF
			}
			n := copy(p, buf[off:])
			if n < len(p) {
				return n, io.EOF
			}
			return n, nil
		}).AnyTimes()
		f.EXPECT().Close().Return(nil).AnyTimes()
		return f
	}

	computeRepo := func(t *testing.T, e *MockRepoEnvironmentForTesting, repoName string) (model_analysis.PatchedRepoValue[model_core.CreatedObjectTree], error) {
		return bct.computer.ComputeRepoValue(
			ctx,
			testBuilderView[model_analysis_pb.Repo_KeyView]((&model_analysis_pb.Repo_KeyBuilder{}).SetCanonicalRepo(repoName)),
			e,
		)
	}

	const testRepoName = "rules+++my_repo"

	t.Run("ExtractFormatsFromDownloadAndOverlay", func(t *testing.T) {
		entries := []testArchiveEntry{
			{name: "prefix/", typeflag: tar.TypeDir, mode: 0o755},
			{name: "prefix/old.txt", typeflag: tar.TypeReg, mode: 0o644, body: "hello"},
			{name: "prefix/run.sh", typeflag: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\n"},
			{name: "prefix/link.txt", typeflag: tar.TypeSymlink, linkname: "new.txt"},
		}
		bz2Archive, err := base64.StdEncoding.DecodeString(
			"QlpoOTFBWSZTWbfnPGgAARPfgMvAaAH/gABBBsR/b95gDMgwANjbEKNBoNAAAAAD" +
				"QCFHqeiaEyaaYJ+ojJkNGmRgIpRGKP1ExMI9EYT1NGnpqGNL7iw//onyZXTC0hTZ" +
				"bOoYPFAGuur0PUuWfWRGYA0GvBMVQskkqkCsAV9LTk4vaM8Gq6Y9wkIklgUDhvss" +
				"48SkF0wsVRBEEcJnVPNJEMDM0MkHoJqWHdZGwAcfFilkBLbpBoQGUR7WYoGHhQ+X" +
				"nrFgJ2NKkQe7H4pxN0QLwE64bBCPhlIipooJIASgzHU6rhGOhT2XwL2jOhhKHHen" +
				"K3GG9AO4u5IpwoSFvznjQA==",
		)
		require.NoError(t, err)

		for _, tc := range []struct {
			name         string
			filename     string
			archiveBytes []byte
			stripPrefix  string
			renameFiles  bool
			outputSubdir string
			useLegacyArg bool
			wantFiles    map[string]string
		}{
			{
				name:         "TarGzWithRenameAndOverlay",
				filename:     "pkg.tar.gz",
				archiveBytes: newTestTarball(t, newGzipCompressor, entries),
				stripPrefix:  "prefix",
				renameFiles:  true,
				wantFiles: map[string]string{
					"keep.txt":   "executable:preserved",
					"pkg.tar.gz": "file:" + string(newTestTarball(t, newGzipCompressor, entries)),
					"new.txt":    "file:hello",
					"run.sh":     "executable:#!/bin/sh\n",
					"link.txt":   "symlink:new.txt",
				},
			},
			{
				name:         "TarXz",
				filename:     "pkg.tar.xz",
				archiveBytes: newTestTarball(t, newXZCompressor, entries),
				stripPrefix:  "prefix",
				wantFiles: map[string]string{
					"keep.txt":   "executable:preserved",
					"pkg.tar.xz": "file:" + string(newTestTarball(t, newXZCompressor, entries)),
					"old.txt":    "file:hello",
					"run.sh":     "executable:#!/bin/sh\n",
					"link.txt":   "symlink:new.txt",
				},
			},
			{
				name:         "TarZst",
				filename:     "pkg.tar.zst",
				archiveBytes: newTestTarball(t, newZstdCompressor, entries),
				stripPrefix:  "prefix",
				wantFiles: map[string]string{
					"keep.txt":    "executable:preserved",
					"pkg.tar.zst": "file:" + string(newTestTarball(t, newZstdCompressor, entries)),
					"old.txt":     "file:hello",
					"run.sh":      "executable:#!/bin/sh\n",
					"link.txt":    "symlink:new.txt",
				},
			},
			{
				name:         "TarBz2",
				filename:     "pkg.tar.bz2",
				archiveBytes: bz2Archive,
				wantFiles: map[string]string{
					"keep.txt":                 "executable:preserved",
					"pkg.tar.bz2":              "file:" + string(bz2Archive),
					"dir/":                     "directory",
					"dir/empty":                "file:",
					"dir/file.txt":             "file:Hello",
					"dir/link":                 "symlink:file.txt",
					"dir/tool.sh":              "executable:#!/bin/sh",
					"hardlink":                 "executable:#!/bin/sh",
					"implicit/":                "directory",
					"implicit/nested/":         "directory",
					"implicit/nested/file.txt": "file:Nested",
				},
			},
			{
				name:         "ZipToSubdirWithLegacyStripPrefix",
				filename:     "pkg.zip",
				archiveBytes: newTestZIPArchive(t, []testArchiveEntry{{name: "inner/a.txt", body: "zip-data"}}),
				stripPrefix:  "inner",
				outputSubdir: "sub",
				useLegacyArg: true,
				wantFiles: map[string]string{
					"keep.txt":  "executable:preserved",
					"pkg.zip":   "file:" + string(newTestZIPArchive(t, []testArchiveEntry{{name: "inner/a.txt", body: "zip-data"}})),
					"sub/":      "directory",
					"sub/a.txt": "executable:zip-data",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
					return newInMemoryPoolFile(), nil
				})
				renameExpr := "{}"
				if tc.renameFiles {
					renameExpr = `{"prefix/old.txt": "prefix/new.txt"}`
				}
				outputArg := ""
				if tc.outputSubdir != "" {
					outputArg = fmt.Sprintf(", output = %q", tc.outputSubdir)
				}
				stripArgName := "strip_prefix"
				if tc.useLegacyArg {
					stripArgName = "stripPrefix"
				}
				source := fmt.Sprintf(`
def _impl(ctx):
    ctx.file("keep.txt", "preserved")
    ctx.download(url = "https://example.com/%s", output = %q)
    ctx.extract(
        archive = %q%s,
        %s = %q,
        rename_files = %s,
        watch_archive = "no",
    )
`, tc.filename, tc.filename, tc.filename, outputArg, stripArgName, tc.stripPrefix, renameExpr)

				e := setupRepoEnvironment(t, testRepoName, source)
				archiveFileMsg := makeFileMerkleTree(t, tc.archiveBytes)
				e.EXPECT().GetHTTPFileContentsValue(
					eqKey((&model_analysis_pb.HttpFileContents_KeyBuilder{}).SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
						SetTarget((&model_fetch_pb.TargetBuilder{}).
							SetUrls(protorecord.BuildRepeatedString("https://example.com/" + tc.filename)).Build()).Build())),
				).Return(testMessageBuilderView[model_analysis_pb.HttpFileContents_ValueView](model_core.Nested(archiveFileMsg, (&model_analysis_pb.HttpFileContents_ValueBuilder{}).
					SetExists((&model_fetch_pb.Result_SuccessBuilder{}).
						SetContents(protorecordtest.EmbedWithSameLinks(archiveFileMsg.Message)).Build()))))

				val, err := computeRepo(t, e, testRepoName)
				require.NoError(t, err)
				require.Equal(t, tc.wantFiles, readRepoDirectory(t, val))
			})
		}
	})

	t.Run("ExtractTarFromPatchedFile", func(t *testing.T) {
		tarBytes := newTestTarball(t, newNopCompressor, []testArchiveEntry{
			{name: "src/hello.txt", typeflag: tar.TypeReg, mode: 0o644, body: "from-patched"},
		})
		// Encode tar bytes in Starlark via octal escapes so raw NUL bytes survive syntax.Parse.
		var sb strings.Builder
		for _, b := range tarBytes {
			fmt.Fprintf(&sb, "\\%03o", b)
		}
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
			return newInMemoryPoolFile(), nil
		})
		source := fmt.Sprintf(`
def _impl(ctx):
    ctx.file("out/existing.txt", "stay", executable = False)
    ctx.file("archive.tar", "%s", executable = False)
    ctx.extract(archive = "archive.tar", output = "out", strip_prefix = "src")
`, sb.String())

		e := setupRepoEnvironment(t, testRepoName, source)
		val, err := computeRepo(t, e, testRepoName)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"archive.tar":      "file:" + string(tarBytes),
			"out/":             "directory",
			"out/existing.txt": "file:stay",
			"out/hello.txt":    "file:from-patched",
		}, readRepoDirectory(t, val))
	})

	t.Run("ExtractErrors", func(t *testing.T) {
		t.Run("UnknownFormat", func(t *testing.T) {
			source := `
def _impl(ctx):
    ctx.extract(archive = "archive.unknown")
`
			e := setupRepoEnvironment(t, testRepoName, source)
			_, err := computeRepo(t, e, testRepoName)
			require.ErrorContains(t, err, `cannot derive archive format from file extension of "/input_root/external/rules+++my_repo/archive.unknown"`)
		})

		t.Run("OutsideInputRoot", func(t *testing.T) {
			source := `
def _impl(ctx):
    ctx.extract(archive = "/tmp/outside.tar.gz")
`
			e := setupRepoEnvironment(t, testRepoName, source)
			_, err := computeRepo(t, e, testRepoName)
			require.ErrorContains(t, err, `repository_ctx.extract("/tmp/outside.tar.gz") for files outside the input root has not been implemented yet`)
		})

		t.Run("SymlinkLoop", func(t *testing.T) {
			source := `
def _impl(ctx):
    ctx.symlink("a.zip", "b.zip")
    ctx.symlink("b.zip", "a.zip")
    ctx.extract(archive = "a.zip")
`
			e := setupRepoEnvironment(t, testRepoName, source)
			_, err := computeRepo(t, e, testRepoName)
			require.ErrorContains(t, err, "Maximum number of symbolic link redirections reached")
		})

		t.Run("SymlinkOutsideInputRoot", func(t *testing.T) {
			source := `
def _impl(ctx):
    ctx.symlink("/tmp/outside.zip", "outside_link.zip")
    ctx.extract(archive = "outside_link.zip")
`
			e := setupRepoEnvironment(t, testRepoName, source)
			_, err := computeRepo(t, e, testRepoName)
			require.ErrorContains(t, err, `for files outside the input root has not been implemented yet`)
		})
	})

	t.Run("ExtractViaSymlinkAndRelativeMultiHop", func(t *testing.T) {
		encodeBytes := func(data []byte) string {
			var sb strings.Builder
			for _, b := range data {
				fmt.Fprintf(&sb, "\\%03o", b)
			}
			return sb.String()
		}

		zipBytes := newTestZIPArchive(t, []testArchiveEntry{
			{name: "pkg/mod.py", body: "print('ok')"},
		})
		// Tar containing a relative symlink (sub/rel.zip -> ../pkg.whl) to test
		// relative symlink resolution as well as ctx.symlink's input-root symlinks.
		outerTarBytes := newTestTarball(t, newNopCompressor, []testArchiveEntry{
			{name: "sub/", typeflag: tar.TypeDir, mode: 0o755},
			{name: "sub/rel.zip", typeflag: tar.TypeSymlink, linkname: "../pkg.whl"},
		})

		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
			return newInMemoryPoolFile(), nil
		})
		source := fmt.Sprintf(`
def _impl(ctx):
    ctx.file("pkg.whl", "%s", executable = False)
    ctx.symlink("pkg.whl", "pkg.whl.zip")
    ctx.extract(archive = "pkg.whl.zip", output = "out1")

    ctx.file("outer.tar", "%s", executable = False)
    ctx.extract(archive = "outer.tar")
    ctx.symlink("sub/rel.zip", "hop.zip")
    ctx.extract(archive = "hop.zip", output = "out2")
`, encodeBytes(zipBytes), encodeBytes(outerTarBytes))

		e := setupRepoEnvironment(t, testRepoName, source)
		val, err := computeRepo(t, e, testRepoName)
		require.NoError(t, err)
		contents := readRepoDirectory(t, val)
		require.Equal(t, "executable:print('ok')", contents["out1/pkg/mod.py"])
		require.Equal(t, "executable:print('ok')", contents["out2/pkg/mod.py"])
	})

	t.Run("DownloadAndExtractHeadersRenameAndNoneSafe", func(t *testing.T) {
		tarGz := newTestTarball(t, newGzipCompressor, []testArchiveEntry{
			{name: "pkg/a.txt", typeflag: tar.TypeReg, mode: 0o644, body: "alpha"},
		})
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
			return newInMemoryPoolFile(), nil
		})
		source := `
def _impl(ctx):
    ctx.file("existing.txt", "keep", executable = False)
    ctx.download_and_extract(
        url = "https://example.com/archive.tar.gz",
        headers = {
            "Z-Header": ["v1", "v2"],
            "A-Header": "single",
        },
        rename_files = {"pkg/a.txt": "pkg/renamed.txt"},
        strip_prefix = None,
        stripPrefix = None,
        output = None,
    )
`
		e := setupRepoEnvironment(t, testRepoName, source)

		capturer := createdObjectTreeCapturer{}
		dirEntries := archiveDirectoryToDirectoryRefForTest(t, ctx, bct, capturer, map[string]string{
			"pkg/a.txt": "alpha",
		})
		expectedKey := (&model_analysis_pb.HttpArchiveContents_KeyBuilder{}).
			SetFormat(model_analysis_pb.HttpArchiveContents_Key_TAR_GZ).
			SetFetchOptions((&model_analysis_pb.HttpFetchOptionsBuilder{}).
				SetTarget((&model_fetch_pb.TargetBuilder{}).
					SetUrls(protorecord.BuildRepeatedString("https://example.com/archive.tar.gz")).
					SetHeaders(protorecord.BuildRepeatedMessage(
						(&model_fetch_pb.Target_HeaderBuilder{}).SetName("A-Header").SetValue("single").Build(),
						(&model_fetch_pb.Target_HeaderBuilder{}).SetName("Z-Header").SetValue("v1").Build(),
						(&model_fetch_pb.Target_HeaderBuilder{}).SetName("Z-Header").SetValue("v2").Build(),
					)).Build()).Build())
		e.EXPECT().GetHTTPArchiveContentsValue(eqKey(expectedKey)).Return(
			testMessageBuilderView[model_analysis_pb.HttpArchiveContents_ValueView](
				model_core.Nested(dirEntries, (&model_analysis_pb.HttpArchiveContents_ValueBuilder{}).
					SetExists((&model_analysis_pb.HttpArchiveContents_Value_ExistsBuilder{}).
						SetContents(protorecordtest.EmbedWithSameLinks(dirEntries.Message)).Build())),
			),
		)
		_ = tarGz

		val, err := computeRepo(t, e, testRepoName)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"existing.txt":    "file:keep",
			"pkg/":            "directory",
			"pkg/renamed.txt": "file:alpha",
		}, readRepoDirectory(t, val))
	})

	t.Run("PathReaddirInputRootAndExternalRepo", func(t *testing.T) {
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
			return newInMemoryPoolFile(), nil
		})
		source := `
def _impl(ctx):
    ctx.file("dir/b_file.txt", "b", executable = False)
    ctx.file("dir/a_sub/inside.txt", "i", executable = False)
    ctx.symlink("b_file.txt", "dir/c_link")
    entries = [p.basename for p in ctx.path("dir").readdir(watch = None)]
    if entries != ["a_sub", "b_file.txt", "c_link"]:
        fail("unexpected dir readdir: %r" % (entries,))
    if ctx.path("dir/b_file.txt").readdir() != []:
        fail("expected empty readdir on file")
    if ctx.path("missing_dir").readdir() != []:
        fail("expected empty readdir on missing dir")
    ext_entries = [p.basename for p in ctx.path(Label("@@other+//:BUILD.bazel")).dirname.readdir()]
    if ext_entries != ["BUILD.bazel", "lib.bzl"]:
        fail("unexpected external readdir: %r" % (ext_entries,))
`
		e := setupRepoEnvironment(t, testRepoName, source)
		otherDir := archiveDirectoryToDirectoryRefForTest(t, ctx, bct, createdObjectTreeCapturer{}, map[string]string{
			"BUILD.bazel": "# build",
			"lib.bzl":     "# lib",
		})
		e.EXPECT().GetRepoValue(
			eqKey((&model_analysis_pb.Repo_KeyBuilder{}).SetCanonicalRepo("other+")),
		).Return(testMessageBuilderView[model_analysis_pb.Repo_ValueView](
			model_core.Nested(otherDir, (&model_analysis_pb.Repo_ValueBuilder{}).
				SetRootDirectoryReference(protorecordtest.EmbedWithSameLinks(otherDir.Message))),
		))

		_, err := computeRepo(t, e, testRepoName)
		require.NoError(t, err)
	})

	t.Run("PathReaddirSymlinkDirAndLoop", func(t *testing.T) {
		bct.filePool.EXPECT().NewFile(gomock.Any(), gomock.Any()).DoAndReturn(func(any, any) (filesystem.FileReadWriter, error) {
			return newInMemoryPoolFile(), nil
		})
		source := `
def _impl(ctx):
    ctx.file("real_dir/hello.txt", "hi", executable = False)
    ctx.symlink("real_dir", "link_dir")
    entries = [p.basename for p in ctx.path("link_dir").readdir()]
    if entries != ["hello.txt"]:
        fail("unexpected symlink dir readdir: %r" % (entries,))
    ctx.symlink("real_dir/hello.txt", "link_file")
    if ctx.path("link_file").readdir() != []:
        fail("expected empty readdir on symlink to file")
`
		e := setupRepoEnvironment(t, testRepoName, source)
		_, err := computeRepo(t, e, testRepoName)
		require.NoError(t, err)

		loopSource := `
def _impl(ctx):
    ctx.symlink("loop_a", "loop_b")
    ctx.symlink("loop_b", "loop_a")
    ctx.path("loop_a").readdir()
`
		loopEnv := setupRepoEnvironment(t, testRepoName, loopSource)
		_, err = computeRepo(t, loopEnv, testRepoName)
		require.ErrorContains(t, err, "Maximum number of symbolic link redirections reached")
	})
}

type simpleCapturableDir struct {
	dirs  map[path.Component]*simpleCapturableDir
	files map[path.Component]model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree]
}

func (d *simpleCapturableDir) EnterCapturableDirectory(name path.Component) (*model_filesystem.CreatedDirectory[model_core.CreatedObjectTree], model_filesystem.CapturableDirectory[model_core.CreatedObjectTree, model_core.CreatedObjectTree], error) {
	return nil, d.dirs[name], nil
}

func (d *simpleCapturableDir) OpenForFileMerkleTreeCreation(name path.Component) (model_filesystem.CapturableFile[model_core.CreatedObjectTree], error) {
	return model_filesystem.NewSimpleCapturableFile(model_core.Patch(createdObjectTreeCapturer{}, d.files[name])), nil
}

func (d *simpleCapturableDir) ReadDir() ([]filesystem.FileInfo, error) {
	var entries filesystem.FileInfoList
	for name := range d.dirs {
		entries = append(entries, filesystem.NewFileInfo(name, filesystem.FileTypeDirectory, false))
	}
	for name := range d.files {
		entries = append(entries, filesystem.NewFileInfo(name, filesystem.FileTypeRegularFile, false))
	}
	sort.Sort(entries)
	return entries, nil
}

func (*simpleCapturableDir) Readlink(path.Component) (path.Parser, error) {
	return nil, nil
}

func (*simpleCapturableDir) Close() error { return nil }

func newSimpleCapturableDirectory(t *testing.T, files map[string]string, makeFile func(*testing.T, []byte) model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree]) *simpleCapturableDir {
	root := &simpleCapturableDir{
		dirs:  map[path.Component]*simpleCapturableDir{},
		files: map[path.Component]model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree]{},
	}
	for p, body := range files {
		parts := strings.Split(p, "/")
		cur := root
		for _, dirName := range parts[:len(parts)-1] {
			comp := path.MustNewComponent(dirName)
			child, ok := cur.dirs[comp]
			if !ok {
				child = &simpleCapturableDir{
					dirs:  map[path.Component]*simpleCapturableDir{},
					files: map[path.Component]model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree]{},
				}
				cur.dirs[comp] = child
			}
			cur = child
		}
		cur.files[path.MustNewComponent(parts[len(parts)-1])] = makeFile(t, []byte(body))
	}
	return root
}

func archiveDirectoryToDirectoryRefForTest(
	t *testing.T,
	ctx context.Context,
	bct *baseComputerTester,
	capturer createdObjectTreeCapturer,
	files map[string]string,
) model_core.Message[model_filesystem_pb.DirectoryReferenceView, model_core.CreatedObjectTree] {
	makeFile := func(t *testing.T, data []byte) model_core.Message[model_filesystem_pb.FileContentsView, model_core.CreatedObjectTree] {
		fc, err := model_filesystem.CreateFileMerkleTree(
			ctx,
			bct.newFileCreationParameters(),
			cdc.NewBytesPeeker(data),
			model_filesystem.NewSimpleFileMerkleTreeCapturer[model_core.CreatedObjectTree](capturer),
		)
		require.NoError(t, err)
		return model_core.Unpatch(capturer, fc).Decay()
	}
	capturable := newSimpleCapturableDirectory(t, files, makeFile)
	var created model_filesystem.CreatedDirectory[model_core.CreatedObjectTree]
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return model_filesystem.CreateDirectoryMerkleTree(
			groupCtx,
			semaphore.NewWeighted(1),
			group,
			bct.newDirectoryCreationParameters(),
			capturable,
			model_filesystem.NewSimpleDirectoryMerkleTreeCapturer[model_core.CreatedObjectTree](capturer),
			&created,
		)
	})
	require.NoError(t, group.Wait())
	ref, err := created.CaptureDirectoryReference(ctx, bct.newDirectoryCreationParameters(), capturer)
	require.NoError(t, err)
	return model_core.Unpatch(capturer, model_core.NewPatchedMessage(ref.Message.Build(), ref.Patcher)).Decay()
}
