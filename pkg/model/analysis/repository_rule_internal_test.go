package analysis

import (
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"

	"github.com/stretchr/testify/require"
)

// compiledBzlFileGlobalTestEnvironment provides the values of globals
// declared in .bzl files, keyed by identifier. Globals for which no
// value is provided have not been evaluated yet.
type compiledBzlFileGlobalTestEnvironment struct {
	globals              map[string]func() *model_starlark_pb.ValueBuilder
	requestedIdentifiers []string
}

func (e *compiledBzlFileGlobalTestEnvironment) GetCompiledBzlFileGlobalValue(key *model_analysis_pb.CompiledBzlFileGlobal_KeyBuilder) model_core.Message[model_analysis_pb.CompiledBzlFileGlobal_ValueView, model_core.CreatedObjectTree] {
	identifier := key.GetIdentifier()
	e.requestedIdentifiers = append(e.requestedIdentifiers, identifier)
	global, ok := e.globals[identifier]
	if !ok {
		return model_core.Message[model_analysis_pb.CompiledBzlFileGlobal_ValueView, model_core.CreatedObjectTree]{}
	}
	return model_core.NewSimpleMessage[model_core.CreatedObjectTree](builderToView[model_analysis_pb.CompiledBzlFileGlobal_ValueView](
		(&model_analysis_pb.CompiledBzlFileGlobal_ValueBuilder{}).SetGlobal(global().Build()),
	))
}

func TestGetRepositoryRuleDefinition(t *testing.T) {
	const (
		definitionIdentifier = "@@rules_foo+//foo:defs.bzl%_foo_repository"
		reexportIdentifier   = "@@rules_foo+//foo:repositories.bzl%foo_repository"
		aliasIdentifier      = "@@rules_foo+//:extensions.bzl%foo_repository"
	)

	// newDefinition returns a global holding the definition of a
	// repository rule, whose implementation function is declared in
	// the provided file.
	newDefinition := func(filename string) func() *model_starlark_pb.ValueBuilder {
		return func() *model_starlark_pb.ValueBuilder {
			return (&model_starlark_pb.ValueBuilder{}).SetRepositoryRule(
				(&model_starlark_pb.RepositoryRuleBuilder{}).SetDefinition(
					(&model_starlark_pb.RepositoryRule_DefinitionBuilder{}).SetImplementation(
						(&model_starlark_pb.FunctionBuilder{}).SetFilename(filename).Build(),
					).Build(),
				).Build(),
			)
		}
	}
	// newReference returns a global that refers to a repository rule
	// that is defined by another global.
	newReference := func(identifier string) func() *model_starlark_pb.ValueBuilder {
		return func() *model_starlark_pb.ValueBuilder {
			return (&model_starlark_pb.ValueBuilder{}).SetRepositoryRule(
				(&model_starlark_pb.RepositoryRuleBuilder{}).SetReference(identifier).Build(),
			)
		}
	}

	t.Run("Definition", func(t *testing.T) {
		// If the global holds the definition, its own identifier
		// should be returned.
		e := &compiledBzlFileGlobalTestEnvironment{
			globals: map[string]func() *model_starlark_pb.ValueBuilder{
				definitionIdentifier: newDefinition("@@rules_foo+//foo:defs.bzl"),
			},
		}
		definition, identifier, err := getRepositoryRuleDefinition(e, definitionIdentifier)
		require.NoError(t, err)
		require.True(t, definition.IsSet())
		require.Equal(t, "@@rules_foo+//foo:defs.bzl", definition.Message.GetImplementation().GetFilename())
		require.Equal(t, definitionIdentifier, identifier)
	})

	t.Run("ReferenceChain", func(t *testing.T) {
		// If the global refers to a repository rule that is
		// defined elsewhere, the identifier of the global
		// holding the definition should be returned, so that
		// it does not matter through which global the
		// repository rule is reached.
		e := &compiledBzlFileGlobalTestEnvironment{
			globals: map[string]func() *model_starlark_pb.ValueBuilder{
				aliasIdentifier:      newReference(reexportIdentifier),
				reexportIdentifier:   newReference(definitionIdentifier),
				definitionIdentifier: newDefinition("@@rules_foo+//foo:defs.bzl"),
			},
		}
		definition, identifier, err := getRepositoryRuleDefinition(e, aliasIdentifier)
		require.NoError(t, err)
		require.True(t, definition.IsSet())
		require.Equal(t, "@@rules_foo+//foo:defs.bzl", definition.Message.GetImplementation().GetFilename())
		require.Equal(t, definitionIdentifier, identifier)
		require.Equal(t, []string{aliasIdentifier, reexportIdentifier, definitionIdentifier}, e.requestedIdentifiers)
	})

	t.Run("MissingDependency", func(t *testing.T) {
		// If a global in the chain has not been evaluated yet,
		// an unset message should be returned without an error.
		e := &compiledBzlFileGlobalTestEnvironment{
			globals: map[string]func() *model_starlark_pb.ValueBuilder{
				aliasIdentifier: newReference(reexportIdentifier),
			},
		}
		definition, identifier, err := getRepositoryRuleDefinition(e, aliasIdentifier)
		require.NoError(t, err)
		require.False(t, definition.IsSet())
		require.Empty(t, identifier)
		require.Equal(t, []string{aliasIdentifier, reexportIdentifier}, e.requestedIdentifiers)
	})

	t.Run("SelfReference", func(t *testing.T) {
		e := &compiledBzlFileGlobalTestEnvironment{
			globals: map[string]func() *model_starlark_pb.ValueBuilder{
				aliasIdentifier:    newReference(reexportIdentifier),
				reexportIdentifier: newReference(aliasIdentifier),
			},
		}
		_, _, err := getRepositoryRuleDefinition(e, aliasIdentifier)
		require.EqualError(t, err, "repository rule \"@@rules_foo+//:extensions.bzl%foo_repository\" refers to itself")
	})
}
