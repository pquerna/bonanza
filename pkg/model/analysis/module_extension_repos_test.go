package analysis_test

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord/protorecordtest"
	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestModuleExtensionRepos(t *testing.T) {
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	bct := newBaseComputerTester(ctrl)

	compileExtension := func(t *testing.T, source string) (model_core.Message[model_starlark_pb.ModuleExtensionView, model_core.CreatedObjectTree], model_core.Message[model_starlark_pb.CompiledProgramView, model_core.CreatedObjectTree]) {
		filename := util.Must(label.NewCanonicalLabel("@@rules+//:ext.bzl"))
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
		encodedExt, err := model_starlark.EncodeValue(
			thread,
			module.Globals()["ext"],
			nil,
			nil,
			encodingOptions,
		)
		require.NoError(t, err)
		encodedExtView := model_core.Unpatch(capturer, encodedExt).Decay()
		encodedProgramBuilder, err := model_starlark.EncodeCompiledProgram(thread, program, module.Globals(), encodingOptions)
		require.NoError(t, err)
		return model_core.Nested(encodedExtView, encodedExtView.Message.GetModuleExtension()),
			model_core.Unpatch(capturer, model_core.BuildPatched(encodedProgramBuilder)).Decay()
	}

	computeExtension := func(t *testing.T, source string) error {
		extDef, program := compileExtension(t, source)
		e := NewMockModuleExtensionReposEnvironmentForTesting(ctrl)
		capturer := createdObjectTreeCapturer{}

		var resolver model_starlark.PathResolver
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/input_root"), &resolver))
		actionEncoders := util.Must(bct.computer.ComputeActionEncodersObject(
			model_core.NewSimpleMessage[model_core.CreatedObjectTree](
				testBuilderView[model_analysis_pb.ActionEncoders_ValueView](&model_analysis_pb.ActionEncoders_ValueBuilder{}),
			),
		))

		e.EXPECT().GetAnalysisEncodersObject(gomock.Any()).Return(bct.newAnalysisEncoders(), true).AnyTimes()
		e.EXPECT().GetStarlarkValueEncodersObject(gomock.Any()).Return(bct.newStarlarkValueEncoders(), true).AnyTimes()
		e.EXPECT().GetFileCreationParametersObject(gomock.Any()).Return(bct.newFileCreationParameters(), true).AnyTimes()
		e.EXPECT().GetActionEncodersObject(gomock.Any()).Return(actionEncoders, true).AnyTimes()
		e.EXPECT().GetStableInputRootPathObject(gomock.Any()).Return(resolver.CurrentPath, true).AnyTimes()
		e.EXPECT().GetBuiltinsModuleNamesValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.BuiltinsModuleNames_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree](&model_analysis_pb.BuiltinsModuleNames_ValueBuilder{}),
		)).AnyTimes()
		e.EXPECT().GetUsedModuleExtensionValue(
			eqKey((&model_analysis_pb.UsedModuleExtension_KeyBuilder{}).SetModuleExtension("rules++abcdef+ext")),
		).Return(testMessageBuilderView[model_analysis_pb.UsedModuleExtension_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.UsedModuleExtension_ValueBuilder{}).
				SetModuleExtension((&model_analysis_pb.ModuleExtensionBuilder{}).
					SetIdentifier("@@rules+//:ext.bzl%ext").Build())),
		))
		e.EXPECT().GetCompiledBzlFileGlobalValue(
			eqKey((&model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder{}).SetIdentifier("@@rules+//:ext.bzl%ext")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](
			model_core.Nested(extDef, (&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).
				SetGlobal((&model_starlark_pb.ValueBuilder{}).
					SetModuleExtension(protorecordtest.EmbedWithSameLinks(extDef.Message)).Build())),
		))
		e.EXPECT().GetCompiledBzlFileValue(
			eqKey((&model_analysis_pb.CompiledBzlFile_KeyBuilder{}).SetLabel("@@rules+//:ext.bzl")),
		).Return(testMessageBuilderView[model_analysis_pb.CompiledBzlFile_ValueView](
			model_core.Nested(program, (&model_analysis_pb.CompiledBzlFile_ValueBuilder{}).
				SetCompiledProgram(protorecordtest.EmbedWithSameLinks(program.Message))),
		)).AnyTimes()
		e.EXPECT().GetRegisteredRepoPlatformValue(gomock.Any()).Return(testMessageBuilderView[model_analysis_pb.RegisteredRepoPlatform_ValueView](
			model_core.NewSimpleMessage[model_core.CreatedObjectTree]((&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).
				SetRepoPlatform((&model_analysis_pb.RepoPlatformBuilder{}).
					SetOsArch("amd64").
					SetOsName("linux").Build())),
		)).AnyTimes()
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).DoAndReturn(capturer.ReferenceObject).AnyTimes()

		_, err := bct.computer.ComputeModuleExtensionReposValue(
			ctx,
			testBuilderView[model_analysis_pb.ModuleExtensionRepos_KeyView]((&model_analysis_pb.ModuleExtensionRepos_KeyBuilder{}).SetModuleExtension("rules++abcdef+ext")),
			e,
		)
		return err
	}

	t.Run("ExtensionMetadataAndFactsVersionValid", func(t *testing.T) {
		source := `
def _impl(mctx):
    if len(mctx.facts) != 0 or mctx.facts.get("missing") != None:
        fail("expected empty facts")
    return mctx.extension_metadata(
        root_module_direct_deps = "all",
        root_module_direct_dev_deps = ["r1"],
        reproducible = True,
        facts = {"key": "value"},
    )

ext = module_extension(
    implementation = _impl,
    facts_version = 1,
)
`
		require.NoError(t, computeExtension(t, source))
	})

	t.Run("ExtensionMetadataListAndAll", func(t *testing.T) {
		source := `
def _impl(mctx):
    return mctx.extension_metadata(
        root_module_direct_deps = ["r1", "r2"],
        root_module_direct_dev_deps = "all",
        facts = None,
    )

ext = module_extension(implementation = _impl)
`
		require.NoError(t, computeExtension(t, source))
	})

	t.Run("ExtensionMetadataPairedDepsError", func(t *testing.T) {
		source := `
def _impl(mctx):
    return mctx.extension_metadata(root_module_direct_deps = "all")

ext = module_extension(implementation = _impl)
`
		err := computeExtension(t, source)
		require.ErrorContains(t, err, "if one of root_module_direct_deps and root_module_direct_dev_deps is specified, the other must also be specified")
	})

	t.Run("ExtensionMetadataInvalidDirectDepsValue", func(t *testing.T) {
		source := `
def _impl(mctx):
    return mctx.extension_metadata(
        root_module_direct_deps = "some",
        root_module_direct_dev_deps = "all",
    )

ext = module_extension(implementation = _impl)
`
		err := computeExtension(t, source)
		require.ErrorContains(t, err, `want "all" or list of strings`)
	})

	t.Run("ExtensionInvalidReturnValue", func(t *testing.T) {
		source := `
def _impl(mctx):
    return 42

ext = module_extension(implementation = _impl)
`
		err := computeExtension(t, source)
		require.ErrorContains(t, err, "module extension implementation returned int, want None or extension_metadata")
	})

	t.Run("FactsIsImmutable", func(t *testing.T) {
		source := `
def _impl(mctx):
    mctx.facts["k"] = "v"

ext = module_extension(implementation = _impl)
`
		err := computeExtension(t, source)
		require.ErrorContains(t, err, "trying to mutate a frozen dict value")
	})
}
