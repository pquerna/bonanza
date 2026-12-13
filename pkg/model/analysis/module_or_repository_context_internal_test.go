package analysis

import (
	"errors"
	"fmt"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_filesystem "bonanza.build/pkg/model/filesystem"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	"bonanza.build/pkg/starlark/eval"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

// getenvTestEnvironment provides the values that getenv() is permitted
// to request. Requesting any other value panics, as the embedded
// interface is nil.
type getenvTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	environmentVariables         map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder
	stableInputRootPath          *model_starlark.BarePath
	requestedNames               []string
	requestedStableInputRootPath bool
}

func (e *getenvTestEnvironment) GetRepoEnvironmentVariableValue(key *model_analysis_pb.RepoEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	name := builderToView[model_analysis_pb.RepoEnvironmentVariable_KeyView](key).GetName()
	e.requestedNames = append(e.requestedNames, name)
	value, ok := e.environmentVariables[name]
	if !ok {
		return model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariable_ValueView](value))
}

func (e *getenvTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requestedStableInputRootPath = true
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

func TestModuleOrRepositoryContextGetenv(t *testing.T) {
	var stableInputRootPath model_starlark.PathResolver
	require.NoError(t, path.Resolve(path.UNIXFormat.NewParser("/stable/root"), &stableInputRootPath))

	newValue := func(environmentVariable *model_command_pb.EnvironmentVariableBuilder) *model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
		return (&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{}).
			SetEnvironmentVariable(environmentVariable.Build())
	}
	newPlainValue := func(name, value string) *model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
		return newValue((&model_command_pb.EnvironmentVariableBuilder{}).
			SetName(name).
			SetValue(model_command.NewPlainStringTemplate(value)))
	}
	// getenv calls getenv() through a Starlark thread, as module
	// extensions and repository rules do.
	getenv := func(environmentVariables map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder, stableInputRootPath *model_starlark.BarePath, args ...eval.Value) (*getenvTestEnvironment, eval.Value, error) {
		e := &getenvTestEnvironment{
			environmentVariables: environmentVariables,
			stableInputRootPath:  stableInputRootPath,
		}
		mrc := &moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			context:          t.Context(),
			environment:      e,
			repoPlatformName: defaultRepoPlatformName,
		}
		value, err := eval.Call(
			eval.NewThread(t.Context(), nil),
			eval.NewBuiltin("repository_ctx.getenv", mrc.doGetenv),
			eval.Args{Positional: args},
		)
		return e, value, err
	}

	t.Run("NotEvaluatedYet", func(t *testing.T) {
		// Only the environment variable that is read should be
		// requested, so that changes to other environment
		// variables don't invalidate the caller.
		e, _, err := getenv(nil, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
	})

	t.Run("Set", func(t *testing.T) {
		e, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue("JAVA_HOME", "/usr/lib/jvm"),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/usr/lib/jvm"), value)
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.False(t, e.requestedStableInputRootPath)
	})

	t.Run("SetToEmpty", func(t *testing.T) {
		// Environment variables that are set to the empty
		// string should not yield the default value.
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newPlainValue("JAVA_HOME", ""),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String(""), value)
	})

	t.Run("UnsetWithDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue(nil),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"), eval.String("/opt/jdk"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/opt/jdk"), value)
	})

	t.Run("UnsetWithoutDefault", func(t *testing.T) {
		_, value, err := getenv(map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue(nil),
		}, stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.Equal(t, eval.None, value)
	})

	newTemplatedEnvironmentVariables := func() map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder {
		return map[string]*model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{
			"JAVA_HOME": newValue((&model_command_pb.EnvironmentVariableBuilder{}).
				SetName("JAVA_HOME").
				SetValue((&model_command_pb.StringTemplateBuilder{}).
					SetParts(protorecord.BuildRepeatedMessage(
						(&model_command_pb.StringTemplate_PartBuilder{}).
							SetInputRootAbsolutePath((&wellknown.EmptyBuilder{}).Build()).
							SetSuffix("/jdk").
							Build(),
					)).
					Build())),
		}
	}

	t.Run("InputRootAbsolutePath", func(t *testing.T) {
		// Directives in the value should be expanded, using the
		// stable input root path as the absolute path of the
		// input root.
		e, value, err := getenv(newTemplatedEnvironmentVariables(), stableInputRootPath.CurrentPath, eval.String("JAVA_HOME"))
		require.NoError(t, err)
		require.Equal(t, eval.String("/stable/root/jdk"), value)
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.True(t, e.requestedStableInputRootPath)
	})

	t.Run("InputRootAbsolutePathNotEvaluatedYet", func(t *testing.T) {
		// If the stable input root path is needed to expand the
		// value but has not been computed yet, the evaluation
		// should be restarted.
		e, _, err := getenv(newTemplatedEnvironmentVariables(), nil, eval.String("JAVA_HOME"))
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
		require.Equal(t, []string{"JAVA_HOME"}, e.requestedNames)
		require.True(t, e.requestedStableInputRootPath)
	})
}

// repoPlatformTestEnvironment provides the repo platform on which a
// repository rule is evaluated, and the properties of that repo
// platform. All requests are recorded, together with the name of the
// repo platform they are for. The values that are needed to run
// commands and to capture files are reported as not being evaluated
// yet. Requesting any other value panics, as the embedded interface is
// nil.
type repoPlatformTestEnvironment struct {
	moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	// The name of the repo platform on which the repository rule
	// is evaluated. If empty, it has not been evaluated yet.
	repoPlatformName string
	// If set, the public key of the workers of the repo platform.
	execPKIXPublicKey   []byte
	operatingSystem     *model_analysis_pb.RepoPlatform_OperatingSystemBuilder
	stableInputRootPath *model_starlark.BarePath
	requests            []string
}

func (e *repoPlatformTestEnvironment) GetRepoStrategyValue(key *model_analysis_pb.RepoStrategy_KeyBuilder) model_core.Message[model_analysis_pb.RepoStrategy_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoStrategy "+key.GetIdentifier())
	if e.repoPlatformName == "" {
		return model_core.Message[model_analysis_pb.RepoStrategy_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoStrategy_ValueView](
		(&model_analysis_pb.RepoStrategy_ValueBuilder{}).SetRepoPlatformName(e.repoPlatformName),
	))
}

func (e *repoPlatformTestEnvironment) GetRegisteredRepoPlatformValue(key *model_analysis_pb.RegisteredRepoPlatform_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatform_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RegisteredRepoPlatform "+key.GetName())
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatform_ValueView](
		(&model_analysis_pb.RegisteredRepoPlatform_ValueBuilder{}).SetRepoPlatform(
			(&model_analysis_pb.RepoPlatformBuilder{}).
				SetName(key.GetName()).
				SetExecPkixPublicKey(e.execPKIXPublicKey).
				Build(),
		),
	))
}

func (e *repoPlatformTestEnvironment) GetRegisteredRepoPlatformOperatingSystemValue(key *model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder) model_core.Message[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RegisteredRepoPlatformOperatingSystem "+key.GetRepoPlatformName())
	value := &model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueBuilder{}
	if e.operatingSystem != nil {
		value.SetOperatingSystem(e.operatingSystem.Build())
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RegisteredRepoPlatformOperatingSystem_ValueView](value))
}

func (e *repoPlatformTestEnvironment) GetRepoEnvironmentVariableValue(key *model_analysis_pb.RepoEnvironmentVariable_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariable_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, fmt.Sprintf("RepoEnvironmentVariable %s %s", key.GetRepoPlatformName(), key.GetName()))
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.RepoEnvironmentVariable_ValueView](
		&model_analysis_pb.RepoEnvironmentVariable_ValueBuilder{},
	))
}

func (e *repoPlatformTestEnvironment) GetStableInputRootPathObject(key *model_analysis_pb.StableInputRootPath_KeyBuilder) (*model_starlark.BarePath, bool) {
	e.requests = append(e.requests, "StableInputRootPath "+key.GetRepoPlatformName())
	return e.stableInputRootPath, e.stableInputRootPath != nil
}

func (e *repoPlatformTestEnvironment) GetActionEncodersObject(key *model_analysis_pb.ActionEncoders_KeyBuilder) (*ActionEncoders[model_core.CreatedObjectTree, model_core.CreatedObjectTree], bool) {
	e.requests = append(e.requests, "ActionEncoders")
	return nil, false
}

func (*repoPlatformTestEnvironment) GetDirectoryCreationParametersObject(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) (*model_filesystem.DirectoryCreationParameters, bool) {
	return nil, false
}

func (*repoPlatformTestEnvironment) GetDirectoryCreationParametersValue(key *model_analysis_pb.DirectoryCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree] {
	return model_core.Message[model_analysis_pb.DirectoryCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (*repoPlatformTestEnvironment) GetFileCreationParametersObject(key *model_analysis_pb.FileCreationParameters_KeyBuilder) (*model_filesystem.FileCreationParameters, bool) {
	return nil, false
}

func (*repoPlatformTestEnvironment) GetFileCreationParametersValue(key *model_analysis_pb.FileCreationParameters_KeyBuilder) model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree] {
	return model_core.Message[model_analysis_pb.FileCreationParameters_ValueView, model_core.CreatedObjectTree]{}
}

func (e *repoPlatformTestEnvironment) GetRepoEnvironmentVariablesValue(key *model_analysis_pb.RepoEnvironmentVariables_KeyBuilder) model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "RepoEnvironmentVariables "+key.GetRepoPlatformName())
	return model_core.Message[model_analysis_pb.RepoEnvironmentVariables_ValueView, model_core.CreatedObjectTree]{}
}

func (e *repoPlatformTestEnvironment) GetSourceTreeValue(key *model_analysis_pb.SourceTree_KeyBuilder) model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree] {
	e.requests = append(e.requests, "SourceTree "+key.GetPath())
	return model_core.Message[model_analysis_pb.SourceTree_ValueView, model_core.CreatedObjectTree]{}
}

func TestModuleOrRepositoryContextRepoPlatform(t *testing.T) {
	const identifier = "@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule"
	const repoStrategyRequest = "RepoStrategy " + identifier
	const noWorkersError = "repository rule \"@@rules_java+//toolchains:local_java_repository.bzl%_local_java_repository_rule\" is evaluated on repo platform \"none\", which has no workers to run commands on or to capture files from; use --repo_strategy=_local_java_repository_rule=<platform> to evaluate it on a repo platform that has workers"

	type testModuleOrRepositoryContext = moduleOrRepositoryContext[model_core.CreatedObjectTree, model_core.CreatedObjectTree]

	newBarePath := func(p string) *model_starlark.BarePath {
		var resolver model_starlark.PathResolver
		require.NoError(t, path.Resolve(path.UNIXFormat.NewParser(p), &resolver))
		return resolver.CurrentPath
	}
	repoComponent := path.MustNewComponent("rules_java++toolchains+local_jdk")

	// newContext creates a repository context for a repo whose
	// contents are stored in the provided directory, with all
	// parameters needed to inspect the input root already loaded.
	newContext := func(e moduleOrRepositoryContextEnvironment[model_core.CreatedObjectTree, model_core.CreatedObjectTree], repoDirectory *testChangeTrackingDirectory) *testModuleOrRepositoryContext {
		return &testModuleOrRepositoryContext{
			context:     t.Context(),
			environment: e,
			subdirectoryComponents: []path.Component{
				model_starlark.ComponentExternal,
				repoComponent,
			},
			kind:       "repository rule",
			identifier: identifier,

			directoryCreationParameters: &model_filesystem.DirectoryCreationParameters{},
			directoryLoadOptions: &changeTrackingDirectoryLoadOptions[model_core.CreatedObjectTree]{
				context: t.Context(),
			},
			directoryReaders: &DirectoryReaders[model_core.CreatedObjectTree]{},
			fileReader:       &model_filesystem.FileReader[model_core.CreatedObjectTree]{},

			inputRootDirectory: &testChangeTrackingDirectory{
				directories: map[path.Component]*testChangeTrackingDirectory{
					model_starlark.ComponentExternal: {
						directories: map[path.Component]*testChangeTrackingDirectory{
							repoComponent: repoDirectory,
						},
					},
				},
			},
		}
	}
	// newNoneEnvironment creates an environment in which the
	// repository rule is evaluated on the built-in repo platform
	// that has no workers and no properties.
	newNoneEnvironment := func() *repoPlatformTestEnvironment {
		return &repoPlatformTestEnvironment{
			repoPlatformName:    "none",
			stableInputRootPath: newBarePath(repoPlatformWithoutWorkersInputRootPath),
		}
	}
	// newLinuxEnvironment creates an environment in which the
	// repository rule is evaluated on a repo platform that has
	// workers.
	newLinuxEnvironment := func() *repoPlatformTestEnvironment {
		return &repoPlatformTestEnvironment{
			repoPlatformName:    "linux",
			execPKIXPublicKey:   []byte("key"),
			stableInputRootPath: newBarePath("/stable/root"),
		}
	}
	// newRepoDirectory creates the contents of a repo that contains
	// a symbolic link with the provided target.
	newRepoDirectory := func(target string) *testChangeTrackingDirectory {
		return &testChangeTrackingDirectory{
			directories: map[path.Component]*testChangeTrackingDirectory{
				path.MustNewComponent("bin"): {},
			},
			symlinks: map[path.Component]path.Parser{
				path.MustNewComponent("jdk"): path.UNIXFormat.NewParser(target),
			},
		}
	}
	call := func(name string, fn eval.BuiltinFunc, args ...eval.Value) (eval.Value, error) {
		return eval.Call(
			eval.NewThread(t.Context(), nil),
			eval.NewBuiltin(name, fn),
			eval.Args{Positional: args},
		)
	}

	t.Run("NotEvaluatedYet", func(t *testing.T) {
		// Nothing can be requested from a repo platform before
		// it is known on which one the repository rule is
		// evaluated.
		e := &repoPlatformTestEnvironment{}
		mrc := newContext(e, &testChangeTrackingDirectory{})
		_, err := mrc.Exists(newBarePath("/usr/bin/java"))
		require.Equal(t, evaluation.ErrMissingDependency, err)
		_, err = call("repository_ctx.getenv", mrc.doGetenv, eval.String("HOME"))
		require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
		_, err = (&repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{moduleOrRepositoryContext: mrc}).Attr(nil, "name")
		require.Equal(t, evaluation.ErrMissingDependency, err)
		require.Equal(t, []string{repoStrategyRequest, repoStrategyRequest, repoStrategyRequest}, e.requests)
	})

	t.Run("NoneProbes", func(t *testing.T) {
		// On a repo platform without workers, paths outside the
		// input root don't exist, and no programs can be found.
		// Only values of repo platform "none" should be
		// requested, which are the same in all builds. No
		// commands should be run: the test environment panics
		// if their results are requested.
		e := newNoneEnvironment()
		mrc := newContext(e, &testChangeTrackingDirectory{})

		exists, err := mrc.Exists(newBarePath("/usr/bin/java"))
		require.NoError(t, err)
		require.False(t, exists)

		isDir, err := mrc.IsDir(newBarePath("/usr/lib/jvm"))
		require.NoError(t, err)
		require.False(t, isDir)

		program, err := call("repository_ctx.which", mrc.doWhich, eval.String("java"))
		require.NoError(t, err)
		require.Equal(t, eval.None, program)

		// Paths inside the input root are not affected.
		exists, err = mrc.Exists(newBarePath("/input_root/external/rules_java++toolchains+local_jdk"))
		require.NoError(t, err)
		require.True(t, exists)

		// It has no properties either.
		value, err := call("repository_ctx.getenv", mrc.doGetenv, eval.String("HOME"), eval.String("fallback"))
		require.NoError(t, err)
		require.Equal(t, eval.String("fallback"), value)
		ro := &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{moduleOrRepositoryContext: mrc}
		for _, name := range []string{"arch", "name"} {
			value, err := ro.Attr(nil, name)
			require.NoError(t, err)
			require.Equal(t, eval.String(""), value)
		}

		require.Equal(t, []string{
			repoStrategyRequest,
			"StableInputRootPath none",
			"RegisteredRepoPlatform none",
			"RepoEnvironmentVariable none HOME",
			"RegisteredRepoPlatformOperatingSystem none",
			"RegisteredRepoPlatformOperatingSystem none",
		}, e.requests)
	})

	t.Run("OperatingSystemNotAnnounced", func(t *testing.T) {
		// Only the built-in repo platform yields empty strings
		// for the properties of the operating system. On any
		// other repo platform that doesn't announce them,
		// including ones without workers, reading them should
		// fail.
		e := newNoneEnvironment()
		e.repoPlatformName = "empty-host"
		ro := &repositoryOS[model_core.CreatedObjectTree, model_core.CreatedObjectTree]{
			moduleOrRepositoryContext: newContext(e, &testChangeTrackingDirectory{}),
		}
		_, err := ro.Attr(nil, "name")
		require.EqualError(t, err, "repo platform \"empty-host\" does not announce repository_os.name; provide --repo_platform_os_name=empty-host=<value>")
		_, err = ro.Attr(nil, "arch")
		require.EqualError(t, err, "repo platform \"empty-host\" does not announce repository_os.arch; provide --repo_platform_os_arch=empty-host=<value>")

		// If it does announce them, they can be read without
		// it having workers.
		e.operatingSystem = (&model_analysis_pb.RepoPlatform_OperatingSystemBuilder{}).
			SetArch("riscv64").
			SetName("freebsd")
		name, err := ro.Attr(nil, "name")
		require.NoError(t, err)
		require.Equal(t, eval.String("freebsd"), name)
	})

	t.Run("NoneErrors", func(t *testing.T) {
		// Anything that needs a host should fail with an error
		// that names the repository rule and states how to
		// place it.
		hostPath := newBarePath("/usr/lib/jvm")
		for name, run := range map[string]func(*testModuleOrRepositoryContext) error{
			"repository_ctx.execute": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("java"), eval.String("-version")}))
				return err
			},
			"repository_ctx.read": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.read", mrc.doRead, eval.String("/etc/hosts"))
				return err
			},
			"path.readdir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Readdir(hostPath)
				return err
			},
			"path.realpath": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Realpath(hostPath)
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := newNoneEnvironment()
				err := run(newContext(e, &testChangeTrackingDirectory{}))
				require.EqualError(t, err, noWorkersError)
				require.Contains(t, e.requests, "RegisteredRepoPlatform none")
			})
		}

		t.Run("SymlinkCapture", func(t *testing.T) {
			// Symbolic links pointing to locations outside
			// the input root can't be redirected to files
			// captured from the repo platform. The capture
			// should not be requested.
			e := newNoneEnvironment()
			err := newContext(e, newRepoDirectory("/usr/lib/jvm")).relativizeSymlinks(1)
			require.EqualError(t, err, "symlink \"external/rules_java++toolchains+local_jdk/jdk\" with target \"/usr/lib/jvm\": "+noWorkersError)
			require.Equal(t, []string{repoStrategyRequest, "StableInputRootPath none", "RegisteredRepoPlatform none"}, e.requests)
		})

		t.Run("SymlinkInsideRepo", func(t *testing.T) {
			// Symbolic links pointing to locations inside
			// the repo should still be made relative.
			e := newNoneEnvironment()
			repoDirectory := newRepoDirectory("/input_root/external/rules_java++toolchains+local_jdk/bin")
			require.NoError(t, newContext(e, repoDirectory).relativizeSymlinks(1))
			target, err := getSymlinkTargetString(repoDirectory.symlinks[path.MustNewComponent("jdk")])
			require.NoError(t, err)
			require.Equal(t, "bin", target)
			require.Equal(t, []string{repoStrategyRequest, "StableInputRootPath none"}, e.requests)
		})
	})

	t.Run("ModuleExtension", func(t *testing.T) {
		// Errors should state what kind of object needs to be
		// placed on another repo platform.
		e := newNoneEnvironment()
		e.repoPlatformName = "empty-host"
		mrc := newContext(e, &testChangeTrackingDirectory{})
		mrc.kind = "module extension"
		mrc.identifier = "@@gazelle+//:extensions.bzl%go_deps"
		_, err := call("module_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("go"), eval.String("version")}))
		require.EqualError(t, err, "module extension \"@@gazelle+//:extensions.bzl%go_deps\" is evaluated on repo platform \"empty-host\", which has no workers to run commands on or to capture files from; use --repo_strategy=go_deps=<platform> to evaluate it on a repo platform that has workers")
	})

	t.Run("NamedRepoPlatformWithWorkers", func(t *testing.T) {
		// On a repo platform that has workers, commands should
		// be run on it, using its environment variables.
		for name, run := range map[string]func(*testModuleOrRepositoryContext) error{
			"repository_ctx.execute": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.execute", mrc.doExecute, eval.NewList([]eval.Value{eval.String("java")}))
				return err
			},
			"repository_ctx.which": func(mrc *testModuleOrRepositoryContext) error {
				_, err := call("repository_ctx.which", mrc.doWhich, eval.String("java"))
				return err
			},
			"path.exists": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.Exists(newBarePath("/usr/bin/java"))
				return err
			},
			"path.is_dir": func(mrc *testModuleOrRepositoryContext) error {
				_, err := mrc.IsDir(newBarePath("/usr/bin/java"))
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := newLinuxEnvironment()
				err := run(newContext(e, &testChangeTrackingDirectory{}))
				require.True(t, errors.Is(err, evaluation.ErrMissingDependency))
				require.Contains(t, e.requests, "RegisteredRepoPlatform linux")
				require.Contains(t, e.requests, "RepoEnvironmentVariables linux")
				require.Contains(t, e.requests, "ActionEncoders")
			})
		}

		t.Run("SymlinkCapture", func(t *testing.T) {
			// Files of repo platforms other than the default
			// one are captured into a directory of their own.
			e := newLinuxEnvironment()
			err := newContext(e, newRepoDirectory("/usr/lib/jvm")).relativizeSymlinks(1)
			require.Equal(t, evaluation.ErrMissingDependency, err)
			require.Equal(t, []string{
				repoStrategyRequest,
				"StableInputRootPath linux",
				"RegisteredRepoPlatform linux",
				"SourceTree copied_from_repo_platform.linux/usr/lib/jvm",
			}, e.requests)
		})
	})
}
