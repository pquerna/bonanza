package analysis

import (
	"fmt"
	"iter"
	"maps"
	"slices"

	model_command "bonanza.build/pkg/model/command"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/starlark/syntax"
	"bonanza.build/pkg/storage/object"
)

// repositoryOS is the repository_os object that is exposed as
// module_ctx.os and repository_ctx.os. The values of its attributes
// are only requested when they are read.
type repositoryOS[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	moduleOrRepositoryContext *moduleOrRepositoryContext[TReference, TMetadata]
}

var (
	_ eval.Value    = (*repositoryOS[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ eval.HasAttrs = (*repositoryOS[object.LocalReference, model_core.ReferenceMetadata])(nil)
)

// Repr writes the representation of the value.
func (repositoryOS[TReference, TMetadata]) Repr(_ *eval.Thread, p *eval.Printer) error {
	p.WriteString("<repository_os>")
	return nil
}

func (repositoryOS[TReference, TMetadata]) Type() string {
	return "repository_os"
}

func (repositoryOS[TReference, TMetadata]) Truth(*eval.Thread) (bool, error) {
	return true, nil
}

func (ro *repositoryOS[TReference, TMetadata]) Attr(thread *eval.Thread, name string) (eval.Value, error) {
	mrc := ro.moduleOrRepositoryContext
	switch name {
	case "arch":
		if err := mrc.maybeGetRepoPlatformName(); err != nil {
			return nil, err
		}
		v := mrc.environment.GetRegisteredRepoPlatformOperatingSystemValue((&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName))
		if !v.IsSet() {
			return nil, evaluation.ErrMissingDependency
		}
		return mrc.getRepositoryOSProperty(name, v.Message.GetOperatingSystem().GetArch())
	case "environ":
		return &repositoryOSEnviron[TReference, TMetadata]{moduleOrRepositoryContext: mrc}, nil
	case "name":
		if err := mrc.maybeGetRepoPlatformName(); err != nil {
			return nil, err
		}
		v := mrc.environment.GetRegisteredRepoPlatformOperatingSystemValue((&model_analysis_pb.RegisteredRepoPlatformOperatingSystem_KeyBuilder{}).SetRepoPlatformName(mrc.repoPlatformName))
		if !v.IsSet() {
			return nil, evaluation.ErrMissingDependency
		}
		return mrc.getRepositoryOSProperty(name, v.Message.GetOperatingSystem().GetName())
	default:
		return nil, eval.NoSuchAttrError{Value: ro, Name: name}
	}
}

// getRepositoryOSProperty returns the value of repository_os.arch or
// repository_os.name, given what the repo platform announces for it.
// Repo platforms don't need to announce an operating system, in which
// case reading these fails, so that module extensions and repository
// rules don't silently select files for the wrong one.
//
// Unlike Bazel, in which the host always has an operating system, the
// built-in repo platform without properties yields empty strings, so
// that repository rules that merely test for an operating system, such
// as http_archive(), can be evaluated on it.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepositoryOSProperty(name, value string) (eval.Value, error) {
	if value == "" && mrc.repoPlatformName != noneRepoPlatformName {
		flagValue := "<value>"
		if mrc.repoPlatformName != defaultRepoPlatformName {
			flagValue = mrc.repoPlatformName + "=<value>"
		}
		return nil, fmt.Errorf("repo platform %#v does not announce repository_os.%s; provide --repo_platform_os_%s=%s", mrc.repoPlatformName, name, name, flagValue)
	}
	return eval.String(value), nil
}

func (repositoryOS[TReference, TMetadata]) AttrNames(*eval.Thread) ([]string, error) {
	return []string{
		"arch",
		"environ",
		"name",
	}, nil
}

// getRepoEnvironmentVariable returns the value of a single environment
// variable of module extensions and repository rules, with string
// templates expanded. Only this variable is requested, so that the
// caller does not depend on the others.
func (mrc *moduleOrRepositoryContext[TReference, TMetadata]) getRepoEnvironmentVariable(name string) (string, bool, error) {
	if err := mrc.maybeGetRepoPlatformName(); err != nil {
		return "", false, err
	}
	environmentVariableValue := mrc.environment.GetRepoEnvironmentVariableValue(
		(&model_analysis_pb.RepoEnvironmentVariable_KeyBuilder{}).
			SetName(name).
			SetRepoPlatformName(mrc.repoPlatformName),
	)
	if !environmentVariableValue.IsSet() {
		return "", false, evaluation.ErrMissingDependency
	}
	environmentVariable := environmentVariableValue.Message.GetEnvironmentVariable()
	if !environmentVariable.IsSet() {
		return "", false, nil
	}
	value, err := model_command.ExpandStringTemplate(environmentVariable.GetValue(), mrc.getStableInputRootPathString)
	if err != nil {
		return "", false, fmt.Errorf("environment variable %#v: %w", name, err)
	}
	return value, true, nil
}

// repositoryOSEnviron is the dict that is exposed as
// repository_os.environ. Looking up a variable only requests that
// variable. Operations that need all entries request all environment
// variables.
type repositoryOSEnviron[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	eval.DictMarker

	moduleOrRepositoryContext *moduleOrRepositoryContext[TReference, TMetadata]

	// In-memory copy of all environment variables, constructed the
	// first time an operation needs all of them. It is never
	// exposed, so it is not mutated.
	index eval.Dict
}

var (
	_ eval.Comparable = (*repositoryOSEnviron[object.LocalReference, model_core.ReferenceMetadata])(nil)
	_ eval.Dict       = (*repositoryOSEnviron[object.LocalReference, model_core.ReferenceMetadata])(nil)
)

func (*repositoryOSEnviron[TReference, TMetadata]) Type() string { return "dict" }

// getIndex returns a dict containing all environment variables, sorted
// by name.
func (d *repositoryOSEnviron[TReference, TMetadata]) getIndex(t *eval.Thread) (eval.Dict, error) {
	if d.index == nil {
		mrc := d.moduleOrRepositoryContext
		if err := mrc.maybeGetRepoEnvironmentVariables(); err != nil {
			return nil, err
		}
		repoEnvironmentVariables := mrc.repoEnvironmentVariables
		entries := make([][2]eval.Value, 0, len(repoEnvironmentVariables))
		for _, name := range slices.Sorted(maps.Keys(repoEnvironmentVariables)) {
			entries = append(entries, [2]eval.Value{eval.String(name), eval.String(repoEnvironmentVariables[name])})
		}
		index, err := eval.NewImmutableDict(t, entries)
		if err != nil {
			return nil, err
		}
		d.index = index
	}
	return d.index, nil
}

func (d *repositoryOSEnviron[TReference, TMetadata]) Truth(t *eval.Thread) (bool, error) {
	index, err := d.getIndex(t)
	if err != nil {
		return false, err
	}
	return index.Truth(t)
}

func (d *repositoryOSEnviron[TReference, TMetadata]) Len(t *eval.Thread) (int, error) {
	index, err := d.getIndex(t)
	if err != nil {
		return 0, err
	}
	return index.Len(t)
}

// Get looks up the value of a single environment variable. Unless all
// environment variables have already been obtained, a string key only
// requests the variable it names. Other keys are looked up in the dict
// containing all environment variables, so that they behave as they do
// for any other dict.
func (d *repositoryOSEnviron[TReference, TMetadata]) Get(t *eval.Thread, k eval.Value) (eval.Value, bool, error) {
	mrc := d.moduleOrRepositoryContext
	if name, ok := k.(eval.String); ok && mrc.repoEnvironmentVariables == nil {
		value, found, err := mrc.getRepoEnvironmentVariable(string(name))
		if err != nil || !found {
			return nil, false, err
		}
		return eval.String(value), true, nil
	}

	index, err := d.getIndex(t)
	if err != nil {
		return nil, false, err
	}
	return index.Get(t, k)
}

func (d *repositoryOSEnviron[TReference, TMetadata]) Items(t *eval.Thread, errOut *error) iter.Seq2[eval.Value, eval.Value] {
	return func(yield func(eval.Value, eval.Value) bool) {
		index, err := d.getIndex(t)
		if err != nil {
			*errOut = err
			return
		}
		for key, value := range index.Items(t, errOut) {
			if !yield(key, value) {
				return
			}
		}
	}
}

func (d *repositoryOSEnviron[TReference, TMetadata]) Iterate(t *eval.Thread, errOut *error) iter.Seq[eval.Value] {
	return func(yield func(eval.Value) bool) {
		index, err := d.getIndex(t)
		if err != nil {
			*errOut = err
			return
		}
		for key := range index.Iterate(t, errOut) {
			if !yield(key) {
				return
			}
		}
	}
}

func (d *repositoryOSEnviron[TReference, TMetadata]) Repr(t *eval.Thread, p *eval.Printer) error {
	index, err := d.getIndex(t)
	if err != nil {
		return err
	}
	return index.Repr(t, p)
}

func (d *repositoryOSEnviron[TReference, TMetadata]) CompareSameType(t *eval.Thread, op syntax.Token, y eval.Value, depth int) (bool, error) {
	index, err := d.getIndex(t)
	if err != nil {
		return false, err
	}
	return index.(eval.Comparable).CompareSameType(t, op, y, depth)
}

func (*repositoryOSEnviron[TReference, TMetadata]) SetKey(*eval.Thread, eval.Value, eval.Value) error {
	return eval.NewFrozenError("dict")
}

func (*repositoryOSEnviron[TReference, TMetadata]) Delete(*eval.Thread, eval.Value) (eval.Value, bool, error) {
	return nil, false, eval.NewFrozenError("dict")
}

func (*repositoryOSEnviron[TReference, TMetadata]) Clear(*eval.Thread) error {
	return eval.NewFrozenError("dict")
}
