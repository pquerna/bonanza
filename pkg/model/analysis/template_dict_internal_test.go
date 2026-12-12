package analysis

import (
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func TestTemplateDict(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())
	constructor := eval.NewBuiltin("ctx.actions.template_dict", newTemplateDict[object.LocalReference, model_core.ReferenceMetadata])
	value, err := eval.Call(thread, constructor, eval.Args{})
	require.NoError(t, err)
	dict := value.(*templateDict[object.LocalReference, model_core.ReferenceMetadata])

	add, err := dict.Attr(thread, "add")
	require.NoError(t, err)
	addLiteral := func(key, value string) error {
		_, err := eval.Call(thread, add, eval.Args{Positional: []eval.Value{eval.String(key), eval.String(value)}})
		return err
	}
	require.NoError(t, addLiteral("%z%", "last"))
	require.ErrorContains(t, addLiteral("%z%", "duplicate"), `duplicate substitution key "%z%"`)

	patcher := model_core.NewReferencePatcher[model_core.ReferenceMetadata]()
	defer patcher.Discard()
	_, err = dict.encode(thread, nil, patcher, map[string][]byte{"%z%": []byte("overlap")})
	require.EqualError(t, err, `duplicate substitution key "%z%"`)

	encoded, err := dict.encode(thread, nil, patcher, map[string][]byte{"%m%": []byte("middle"), "%a%": {}})
	require.NoError(t, err)
	values := make([][2]string, 0, len(encoded))
	for _, substitution := range encoded {
		view := protorecord.ToView(substitution)
		require.Equal(t, model_analysis_pb.TargetOutputDefinition_ExpandTemplate_Substitution_Replacement_case, view.WhichValue())
		values = append(values, [2]string{string(view.GetNeedle()), string(view.GetReplacement())})
	}
	require.Equal(t, [][2]string{{"%a%", ""}, {"%m%", "middle"}, {"%z%", "last"}}, values)
	require.Len(t, dict.entries, 1)
}
