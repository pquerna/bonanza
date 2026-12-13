package analysis

import (
	"errors"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/starlark/compile"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/resolve"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/starlark/unpack"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// repositoryOSTestEnvironment provides the values that repository_os
// is permitted to request when reading its arch and name attributes,
// and when looking up individual environment variables. Requesting any
// other value, such as the repo platform as a whole, panics, as the
// embedded interface is nil.
type repositoryOSTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	operatingSystem         *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder
	operatingSystemRequests int

	// Environment variables provided through --repo_env, sorted by
	// name. If nil, the values of RepoEnvironmentVariable and
	// RepoEnvironmentVariables have not been evaluated yet.
	environmentVariables        []*model_command_pb.EnvironmentVariableBuilder
	environmentVariableRequests []string

	stableInputRootPath         *model_starlark.BarePath
	stableInputRootPathRequests int
}

func (e *repositoryOSTestEnvironment) GetRegisteredRepoPlatformOperatingSystemValue(key *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree] {
	e.operatingSystemRequests++
	if e.operatingSystem == nil {
		return model_core.Message[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView](e.operatingSystem))
}

func (e *repositoryOSTestEnvironment) GetRepoEnvironmentVariableValue(key *model_analysis_pb.RepoEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	name := builderToView[model_analysis_pb.RepoEnvironmentVariable_KeyView](key).GetName()
	e.environmentVariableRequests = append(e.environmentVariableRequests, name)
	if e.environmentVariables == nil {
		return model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree]{}
	}
	value := &model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}
	if i := slices.IndexFunc(e.environmentVariables, func(environmentVariable *model_command_pb.EnvironmentVariableBuilder) bool {
		return environmentVariable.GetName() == name
	}); i >= 0 {
		value.SetEnvironmentVariable(e.environmentVariables[i].Build())
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariable_ValueView](value))
}

func (e *repositoryOSTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.stableInputRootPathRequests++
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

// repositoryOSAllVariablesTestEnvironment additionally provides the
// values that are needed to obtain all environment variables at once.
type repositoryOSAllVariablesTestEnvironment struct {
	repositoryOSTestEnvironment

	repoEnvironmentVariablesRequests int
}

// GetActionEncodersObject returns action encoders without any readers,
// as the environment variables are stored in the value of
// RepoEnvironmentVariables itself.
func (*repositoryOSAllVariablesTestEnvironment) GetActionEncodersObject(key *model_analysis_pb.ActionEncoders_KeyBuilder) (*ActionEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree], bool) {
	return &ActionEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{}, true
}

func (e *repositoryOSAllVariablesTestEnvironment) GetRepoEnvironmentVariablesValue(key *model_analysis_pb.RepoEnvironmentVariables_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree] {
	e.repoEnvironmentVariablesRequests++
	if e.environmentVariables == nil {
		return model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree]{}
	}
	leaves := make([]*model_command_pb.EnvironmentVariableListBuilder, 0, len(e.environmentVariables))
	for _, environmentVariable := range e.environmentVariables {
		leaves = append(leaves, (&model_command_pb.EnvironmentVariableListBuilder{}).SetLeaf(environmentVariable.Build()))
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariables_ValueView](
		setTestMessages(
			&model_analysis_pb.RepoEnvironmentVariables_ValueBuilder{},
			leaves,
			(*model_analysis_pb.RepoEnvironmentVariables_ValueBuilder).SetEnvironmentVariables,
		),
	))
}

func TestRepositoryOS(t *testing.T) {
	// newTestRepositoryOS creates a repository_os object that
	// requests values from the provided environment.
	newTestRepositoryOS := func(e moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]) *repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree] {
		return &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			moduleOrRepositoryContext: &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
				context:          t.Context(),
				environment:      e,
				repoPlatformName: defaultRepoPlatformName,
			},
		}
	}
	newLinuxAMD64 := func() *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder {
		return (&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}).
			SetOperatingSystem(
				(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
					SetArch("amd64").
					SetName("linux").
					Build(),
			)
	}
	var stableInputRootPath model_starlark.PathResolver
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/stable/root"), &stableInputRootPath))
	newEnvironmentVariable := func(name, value string) *model_command_pb.EnvironmentVariableBuilder {
		return (&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value))
	}
	// newEnvironmentVariables returns the environment variables
	// provided through --repo_env. The value of JAVA_HOME refers to
	// the input root, which expands to the stable input root path.
	newEnvironmentVariables := func() []*model_command_pb.EnvironmentVariableBuilder {
		return []*model_command_pb.EnvironmentVariableBuilder{
			newEnvironmentVariable("HOME", "/root"),
			(&model_command_pb.EnvironmentVariableBuilder{}).
				SetName("JAVA_HOME").
				SetValue((&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/jdk").
							Build(),
					)).
					Build()),
			newEnvironmentVariable("LANG", "C"),
			newEnvironmentVariable("PATH", "/usr/bin:/bin"),
		}
	}
	newAllVariablesTestEnvironment := func() *repositoryOSAllVariablesTestEnvironment {
		return &repositoryOSAllVariablesTestEnvironment{
			repositoryOSTestEnvironment: repositoryOSTestEnvironment{
				environmentVariables: newEnvironmentVariables(),
				stableInputRootPath:  stableInputRootPath.CurrentPath,
			},
		}
	}
	// newInMemoryRepositoryOS creates a struct whose environ field
	// is an immutable in-memory dict containing the environment
	// variables returned by newEnvironmentVariables(), sorted by
	// name. repository_os.environ should behave identically when
	// all of its entries are needed.
	newInMemoryRepositoryOS := func(t *testing.T) eval.Value {
		environ, err := eval.NewImmutableDict(eval.NewThread(t.Context(), nil), [][2]eval.Value{
			{eval.String("HOME"), eval.String("/root")},
			{eval.String("JAVA_HOME"), eval.String("/stable/root/jdk")},
			{eval.String("LANG"), eval.String("C")},
			{eval.String("PATH"), eval.String("/usr/bin:/bin")},
		})
		require.NoError(t, err)
		return model_starlark.NewStructFromDict[model_core.CreatedObjectTree, model_core.CreatedObjectTree](nil, map[string]any{
			"environ": environ,
		})
	}
	universe := eval.Universe()
	// execSnippet executes Starlark code in which os is
	// predeclared as the provided value, and returns the globals
	// that the code assigned.
	execSnippet := func(t *testing.T, os eval.Value, source string) (map[string]eval.Value, error) {
		f, err := syntax.Parse("snippet.bzl", []byte(source), syntax.Options{})
		require.NoError(t, err)
		predeclared := map[string]eval.Value{"os": os}
		m, err := resolve.File(
			f,
			&resolve.BzlDialect,
			func(name string) bool { _, ok := predeclared[name]; return ok },
			func(name string) bool { _, ok := universe[name]; return ok },
		)
		require.NoError(t, err)
		module := eval.NewInMemoryModule("snippet.bzl", predeclared, nil)
		err = eval.ExecFile(eval.NewThread(t.Context(), universe), compile.File(f, m), module)
		return module.Globals(), err
	}
	// reprGlobals returns the representations of globals returned
	// by execSnippet(), so that they can be compared.
	reprGlobals := func(t *testing.T, globals map[string]eval.Value) map[string]string {
		thread := eval.NewThread(t.Context(), nil)
		reprs := make(map[string]string, len(globals))
		for name, value := range globals {
			repr, err := eval.Repr(thread, value)
			require.NoError(t, err)
			reprs[name] = repr
		}
		return reprs
	}

	t.Run("NoRequestsUntilRead", func(t *testing.T) {
		// Module extensions and repository rules that don't
		// read any attributes should not depend on the repo
		// platform.
		e := &repositoryOSTestEnvironment{}
		os := newTestRepositoryOS(e)
		thread := eval.NewThread(t.Context(), nil)

		typeName, err := eval.Call(thread, universe["type"], eval.Args{Positional: []eval.Value{os}})
		require.NoError(t, err)
		require.Equal(t, eval.String("repository_os"), typeName)

		truth, err := os.Truth(thread)
		require.NoError(t, err)
		require.True(t, truth)

		repr, err := eval.Repr(thread, os)
		require.NoError(t, err)
		require.Equal(t, "<repository_os>", repr)

		attrNames, err := os.AttrNames(thread)
		require.NoError(t, err)
		require.Equal(t, []string{"arch", "environ", "name"}, attrNames)

		environ, err := os.Attr(thread, "environ")
		require.NoError(t, err)
		typeName, err = eval.Call(thread, universe["type"], eval.Args{Positional: []eval.Value{environ}})
		require.NoError(t, err)
		require.Equal(t, eval.String("dict"), typeName)

		require.Zero(t, e.operatingSystemRequests)
		require.Empty(t, e.environmentVariableRequests)
	})

	t.Run("ArchAndName", func(t *testing.T) {
		// Reading the architecture or the name of the operating
		// system should only request the operating system of
		// the repo platform, and not the repo platform as a
		// whole.
		e := &repositoryOSTestEnvironment{operatingSystem: newLinuxAMD64()}
		os := newTestRepositoryOS(e)
		thread := eval.NewThread(t.Context(), nil)

		arch, err := os.Attr(thread, "arch")
		require.NoError(t, err)
		require.Equal(t, eval.String("amd64"), arch)
		require.Equal(t, 1, e.operatingSystemRequests)

		name, err := os.Attr(thread, "name")
		require.NoError(t, err)
		require.Equal(t, eval.String("linux"), name)
		require.Equal(t, 2, e.operatingSystemRequests)
	})

	t.Run("ArchAndNameNotEvaluatedYet", func(t *testing.T) {
		e := &repositoryOSTestEnvironment{}
		os := newTestRepositoryOS(e)
		thread := eval.NewThread(t.Context(), nil)

		_, err := os.Attr(thread, "arch")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))

		_, err = os.Attr(thread, "name")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))

		require.Equal(t, 2, e.operatingSystemRequests)
	})

	t.Run("ArchAndNameNotAnnounced", func(t *testing.T) {
		// Repo platforms don't need to announce an operating
		// system. Reading a property that is not announced
		// should fail with an error naming the flag to provide,
		// instead of yielding an empty string.
		e := &repositoryOSTestEnvironment{operatingSystem: &model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}}
		os := newTestRepositoryOS(e)
		thread := eval.NewThread(t.Context(), nil)

		_, err := os.Attr(thread, "arch")
		require.EqualError(t, err, "repo platform \"default\" does not announce repository_os.arch; provide --repo_platform_os_arch=<value>")
		_, err = os.Attr(thread, "name")
		require.EqualError(t, err, "repo platform \"default\" does not announce repository_os.name; provide --repo_platform_os_name=<value>")

		// A property that is announced can still be read if the
		// other one is not.
		e.operatingSystem.SetOperatingSystem(
			(&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).SetArch("aarch64").Build(),
		)
		arch, err := os.Attr(thread, "arch")
		require.NoError(t, err)
		require.Equal(t, eval.String("aarch64"), arch)
		_, err = os.Attr(thread, "name")
		require.EqualError(t, err, "repo platform \"default\" does not announce repository_os.name; provide --repo_platform_os_name=<value>")

		// For other repo platforms, the flag needs to name it.
		os.moduleOrRepositoryContext.repoPlatformName = "macos"
		_, err = os.Attr(thread, "name")
		require.EqualError(t, err, "repo platform \"macos\" does not announce repository_os.name; provide --repo_platform_os_name=macos=<value>")
	})

	t.Run("Hasattr", func(t *testing.T) {
		// hasattr() should only return False for attributes
		// that don't exist. Errors returned by existing
		// attributes should be propagated, so that evaluation
		// is restarted once their values are available.
		hasattr := func(os eval.Value, name string) (eval.Value, error) {
			return eval.Call(
				eval.NewThread(t.Context(), nil),
				universe["hasattr"],
				eval.Args{Positional: []eval.Value{os, eval.String(name)}},
			)
		}

		os := newTestRepositoryOS(&repositoryOSTestEnvironment{operatingSystem: newLinuxAMD64()})
		v, err := hasattr(os, "arch")
		require.NoError(t, err)
		require.Equal(t, eval.True, v)

		v, err = hasattr(os, "version")
		require.NoError(t, err)
		require.Equal(t, eval.False, v)

		os = newTestRepositoryOS(&repositoryOSTestEnvironment{})
		_, err = hasattr(os, "arch")
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
	})

	t.Run("EnvironLookups", func(t *testing.T) {
		// Looking up environment variables in the way the http
		// rules in bazel_tools do should only request those
		// variables, and not all of them.
		e := &repositoryOSTestEnvironment{
			operatingSystem:      newLinuxAMD64(),
			environmentVariables: newEnvironmentVariables(),
			stableInputRootPath:  stableInputRootPath.CurrentPath,
		}
		globals, err := execSnippet(t, newTestRepositoryOS(e), `
n = os.name
a = "NETRC" in os.environ
b = os.environ.get("HOME", "")
c = os.environ.get("X", "d")
d = os.environ["HOME"]
`)
		require.NoError(t, err)
		require.Equal(t, map[string]eval.Value{
			"n": eval.String("linux"),
			"a": eval.False,
			"b": eval.String("/root"),
			"c": eval.String("d"),
			"d": eval.String("/root"),
		}, globals)
		require.Equal(t, 1, e.operatingSystemRequests)
		require.Equal(t, []string{"NETRC", "HOME", "X", "HOME"}, e.environmentVariableRequests)
		require.Zero(t, e.stableInputRootPathRequests)
	})

	t.Run("EnvironLookupsMissing", func(t *testing.T) {
		// Environment variables that are not set should behave
		// like keys that are absent in any other dict.
		os := newTestRepositoryOS(&repositoryOSTestEnvironment{
			environmentVariables: newEnvironmentVariables(),
		})
		globals, err := execSnippet(t, os, `
a = "X" in os.environ
b = os.environ.get("X")
c = os.environ.get("X", "default")
`)
		require.NoError(t, err)
		require.Equal(t, map[string]eval.Value{
			"a": eval.False,
			"b": eval.None,
			"c": eval.String("default"),
		}, globals)

		_, err = execSnippet(t, os, `d = os.environ["X"]`)
		require.EqualError(t, err, `key "X" not found in dictionary`)
	})

	t.Run("EnvironLookupsNotEvaluatedYet", func(t *testing.T) {
		// If the value of the environment variable has not been
		// computed yet, evaluation should be restarted.
		for _, source := range []string{
			`a = "HOME" in os.environ`,
			`b = os.environ.get("HOME")`,
			`c = os.environ["HOME"]`,
		} {
			e := &repositoryOSTestEnvironment{}
			_, err := execSnippet(t, newTestRepositoryOS(e), source)
			require.True(t, errors.Is(err, evaluation.ErrMissingDependency), source)
			require.Equal(t, []string{"HOME"}, e.environmentVariableRequests, source)
		}
	})

	t.Run("EnvironLookupsInputRootAbsolutePath", func(t *testing.T) {
		// Directives in values should be expanded, using the
		// stable input root path as the absolute path of the
		// input root.
		e := &repositoryOSTestEnvironment{
			environmentVariables: newEnvironmentVariables(),
			stableInputRootPath:  stableInputRootPath.CurrentPath,
		}
		globals, err := execSnippet(t, newTestRepositoryOS(e), `j = os.environ["JAVA_HOME"]`)
		require.NoError(t, err)
		require.Equal(t, map[string]eval.Value{"j": eval.String("/stable/root/jdk")}, globals)
		require.Equal(t, []string{"JAVA_HOME"}, e.environmentVariableRequests)
		require.Equal(t, 1, e.stableInputRootPathRequests)

		e = &repositoryOSTestEnvironment{
			environmentVariables: newEnvironmentVariables(),
		}
		_, err = execSnippet(t, newTestRepositoryOS(e), `j = os.environ["JAVA_HOME"]`)
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
	})

	t.Run("EnvironAllEntries", func(t *testing.T) {
		// Operations that need all entries should request all
		// environment variables once, and
		// behave like an immutable dict containing all
		// environment variables, sorted by name.
		source := `
l = len(os.environ)
b = bool(os.environ)
k = [name for name in os.environ]
ks = os.environ.keys()
v = os.environ.values()
i = os.environ.items()
r = repr(os.environ)
s = str(os.environ)
j = json.encode(os.environ)
e1 = os.environ == {"HOME": "/root", "JAVA_HOME": "/stable/root/jdk", "LANG": "C", "PATH": "/usr/bin:/bin"}
e2 = {"PATH": "/usr/bin:/bin", "LANG": "C", "JAVA_HOME": "/stable/root/jdk", "HOME": "/root"} == os.environ
e3 = os.environ != {"HOME": "/root"}
e4 = os.environ == os.environ
u1 = os.environ | {"TMPDIR": "/tmp"}
u2 = {"HOME": "/home"} | os.environ
`
		e := newAllVariablesTestEnvironment()
		globals, err := execSnippet(t, newTestRepositoryOS(e), source)
		require.NoError(t, err)
		require.Equal(t, 1, e.repoEnvironmentVariablesRequests)
		require.Empty(t, e.environmentVariableRequests)

		got := reprGlobals(t, globals)
		require.Equal(t, "4", got["l"])
		require.Equal(t, `["HOME", "JAVA_HOME", "LANG", "PATH"]`, got["k"])
		require.Equal(t, "True", got["e1"])

		globals, err = execSnippet(t, newInMemoryRepositoryOS(t), source)
		require.NoError(t, err)
		require.Equal(t, reprGlobals(t, globals), got)
	})

	t.Run("EnvironAllEntriesNotEvaluatedYet", func(t *testing.T) {
		// If the environment variables have not been computed
		// yet, operations that need all entries should cause
		// evaluation to be restarted.
		for _, source := range []string{
			`l = len(os.environ)`,
			`k = [name for name in os.environ]`,
			`i = os.environ.items()`,
		} {
			e := &repositoryOSAllVariablesTestEnvironment{}
			_, err := execSnippet(t, newTestRepositoryOS(e), source)
			require.True(t, errors.Is(err, evaluation.ErrMissingDependency), source)
			require.Equal(t, 1, e.repoEnvironmentVariablesRequests, source)
		}
	})

	t.Run("EnvironLookupsAgreeWithAllEntries", func(t *testing.T) {
		// Looking up a single environment variable should yield
		// the same value as obtaining all of them.
		thread := eval.NewThread(t.Context(), nil)
		environ := util.Must(newTestRepositoryOS(newAllVariablesTestEnvironment()).Attr(thread, "environ")).(eval.Dict)
		var errIter error
		for name, value := range environ.Items(thread, &errIter) {
			e := &repositoryOSTestEnvironment{
				environmentVariables: newEnvironmentVariables(),
				stableInputRootPath:  stableInputRootPath.CurrentPath,
			}
			singleValue, found, err := util.Must(newTestRepositoryOS(e).Attr(thread, "environ")).(eval.Dict).Get(thread, name)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, value, singleValue)
			require.Equal(t, []string{string(name.(eval.String))}, e.environmentVariableRequests)
		}
		require.NoError(t, errIter)
	})

	t.Run("EnvironLookupsAfterAllEntries", func(t *testing.T) {
		// Once all environment variables have been obtained,
		// lookups should no longer request individual ones.
		e := newAllVariablesTestEnvironment()
		globals, err := execSnippet(t, newTestRepositoryOS(e), `
environ = os.environ
l = len(environ)
a = environ.get("HOME")
b = "X" in environ
c = os.environ["LANG"]
`)
		require.NoError(t, err)
		require.Equal(t, eval.String("/root"), globals["a"])
		require.Equal(t, eval.False, globals["b"])
		require.Equal(t, eval.String("C"), globals["c"])
		require.Equal(t, 1, e.repoEnvironmentVariablesRequests)
		require.Empty(t, e.environmentVariableRequests)
	})

	t.Run("EnvironNonStringKeys", func(t *testing.T) {
		// Keys that are not strings should be looked up in the
		// same way as in any other dict.
		e := newAllVariablesTestEnvironment()
		globals, err := execSnippet(t, newTestRepositoryOS(e), `a = 1 in os.environ`)
		require.NoError(t, err)
		require.Equal(t, map[string]eval.Value{"a": eval.False}, globals)
		require.Equal(t, 1, e.repoEnvironmentVariablesRequests)
		require.Empty(t, e.environmentVariableRequests)

		_, wantErr := execSnippet(t, newInMemoryRepositoryOS(t), `b = [] in os.environ`)
		require.Error(t, wantErr)
		_, err = execSnippet(t, newTestRepositoryOS(newAllVariablesTestEnvironment()), `b = [] in os.environ`)
		require.EqualError(t, err, wantErr.Error())
	})

	t.Run("EnvironMutation", func(t *testing.T) {
		// Attempting to modify the dict should fail in the same
		// way as for any other immutable dict.
		for _, source := range []string{
			`os.environ["X"] = "y"`,
			`os.environ.clear()`,
			`os.environ.pop("HOME")`,
			`os.environ.popitem()`,
			`os.environ.setdefault("X", "y")`,
			`os.environ.update({"X": "y"})`,
		} {
			_, wantErr := execSnippet(t, newInMemoryRepositoryOS(t), source)
			require.Error(t, wantErr, source)
			_, err := execSnippet(t, newTestRepositoryOS(newAllVariablesTestEnvironment()), source)
			require.EqualError(t, err, wantErr.Error(), source)
		}
	})

	t.Run("EnvironUnpack", func(t *testing.T) {
		// Providing the dict to repository_ctx.execute() should
		// yield all environment variables.
		thread := eval.NewThread(t.Context(), nil)
		e := newAllVariablesTestEnvironment()
		environ, err := newTestRepositoryOS(e).Attr(thread, "environ")
		require.NoError(t, err)

		var environment map[string]string
		require.NoError(t, unpack.Dict(unpack.String, unpack.String).UnpackInto(thread, environ, &environment))
		require.Equal(t, map[string]string{
			"HOME":      "/root",
			"JAVA_HOME": "/stable/root/jdk",
			"LANG":      "C",
			"PATH":      "/usr/bin:/bin",
		}, environment)
		require.Equal(t, 1, e.repoEnvironmentVariablesRequests)
		require.Empty(t, e.environmentVariableRequests)
	})

	t.Run("UnknownAttribute", func(t *testing.T) {
		e := &repositoryOSTestEnvironment{operatingSystem: newLinuxAMD64()}
		os := newTestRepositoryOS(e)
		thread := eval.NewThread(t.Context(), nil)

		_, err := os.Attr(thread, "version")
		var noSuchAttr eval.NoSuchAttrError
		require.True(t, errors.As(err, &noSuchAttr))
		require.Equal(t, "version", noSuchAttr.Name)
		require.Zero(t, e.operatingSystemRequests)
	})
}
