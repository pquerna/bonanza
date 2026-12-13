package starlark_test

import (
	"errors"
	"testing"

	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
)

func TestPackageFunctionAfterTargets(t *testing.T) {
	// Bazel permits calling package() after targets have been
	// declared. Its defaults then also apply to the targets
	// declared before it, as Bazel only consults them when targets
	// are analyzed. Gazelle generates such BUILD files, e.g. for
	// github.com/google/safeopen.
	ctrl, ctx := gomock.WithContext(t.Context(), t)
	encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
	bzlFileBuiltins, buildFileBuiltins := model_starlark.GetBuiltins[object.LocalReference, model_core.CreatedObjectTree]()
	packageBuiltin := buildFileBuiltins["package"]
	aliasBuiltin := util.Must(bzlFileBuiltins["native"].(eval.HasAttrs).Attr(newTestThread(t), "alias"))

	newPackage := func(t *testing.T) (*eval.Thread, *model_starlark.TargetRegistrar[object.LocalReference, model_core.CreatedObjectTree]) {
		objectManager := NewMockObjectManagerForTesting(ctrl)
		targetRegistrar := model_starlark.NewTargetRegistrar[object.LocalReference, model_core.CreatedObjectTree](
			ctx,
			encoder,
			util.Must(chunking.NewParameters(16*1024, 8*(16*1024), object.SHA256V1ReferenceFormat)),
			objectManager,
			model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}),
		)
		t.Cleanup(targetRegistrar.Discard)

		thread := newTestThread(t)
		thread.SetLocal(model_starlark.TargetRegistrarKey, targetRegistrar)
		thread.SetLocal(model_starlark.CanonicalPackageKey, util.Must(label.NewCanonicalPackage("@@main+//foo")))
		thread.SetLocal(model_starlark.LabelResolverKey, NewMockLabelResolver(ctrl))
		thread.SetLocal(model_starlark.ValueEncodingOptionsKey, &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.CreatedObjectTree]{
			Context:                  ctx,
			ObjectEncoder:            encoder,
			ObjectCapturer:           objectManager,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(32*1024, 8*32*1024, object.SHA256V1ReferenceFormat)),
		})
		return thread, targetRegistrar
	}
	// execBuildFile executes a BUILD file that declares an alias
	// before and after calling package(), if requested.
	execBuildFile := func(thread *eval.Thread, aliasBeforePackage bool) error {
		source := `
package(default_visibility = ["//visibility:public"])
alias(name = "after", actual = ":actual")
`
		if aliasBeforePackage {
			source = `
alias(name = "before", actual = ":actual")
` + source
		}
		_, err := execBzlFile(thread, util.Must(label.NewCanonicalLabel("@@main+//foo:BUILD.bazel")), source, map[string]eval.Value{
			"alias":   aliasBuiltin,
			"package": packageBuiltin,
		})
		return err
	}
	isPublic := func(t *testing.T, targetRegistrar *model_starlark.TargetRegistrar[object.LocalReference, model_core.CreatedObjectTree], name string) bool {
		return targetDefinitionView(t, targetRegistrar.GetAndRemoveTarget(name)).GetAlias().GetVisibility().GetTree().GetIncludeSubpackages()
	}

	t.Run("BeforeTargets", func(t *testing.T) {
		thread, targetRegistrar := newPackage(t)
		require.NoError(t, execBuildFile(thread, false))
		require.True(t, isPublic(t, targetRegistrar, "after"))
	})

	t.Run("AfterTargets", func(t *testing.T) {
		// The first evaluation of the BUILD file fails, and
		// yields the attributes computed by package().
		thread, _ := newPackage(t)
		err := execBuildFile(thread, true)
		var packageErr model_starlark.PackageFunctionCalledAfterTargetsError[object.LocalReference]
		require.True(t, errors.As(err, &packageErr), "unexpected error: %v", err)

		// The second evaluation, with these attributes set up
		// front, applies them to all targets.
		thread, targetRegistrar := newPackage(t)
		targetRegistrar.PresetPackageInheritableAttrs(packageErr.InheritableAttrs)
		require.NoError(t, execBuildFile(thread, true))
		require.True(t, isPublic(t, targetRegistrar, "before"))
		require.True(t, isPublic(t, targetRegistrar, "after"))
	})

	t.Run("CalledTwice", func(t *testing.T) {
		thread, targetRegistrar := newPackage(t)
		targetRegistrar.PresetPackageInheritableAttrs(model_core.NewSimpleMessage[object.LocalReference](model_starlark_pb.InheritableAttrsView{}))
		_, err := execBzlFile(thread, util.Must(label.NewCanonicalLabel("@@main+//foo:BUILD.bazel")), `
package(default_visibility = ["//visibility:public"])
package(default_visibility = ["//visibility:public"])
`, map[string]eval.Value{"package": packageBuiltin})
		require.ErrorContains(t, err, "function can only be invoked once")
	})
}
