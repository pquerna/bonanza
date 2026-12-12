package starlark_test

import (
	"testing"

	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	"bonanza.build/pkg/starlark/eval"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestNewDepsetContents(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())

	t.Run("UnhashableStructFields", func(t *testing.T) {
		// Bazel permits depset elements that are immutable,
		// but not hashable. For example, rules_cc places
		// providers containing dicts in depsets. Such elements
		// should still be deduplicated by value.
		newStruct := func(env map[string]string) eval.Value {
			d := eval.NewDict()
			for k, v := range env {
				require.NoError(t, d.SetKey(thread, eval.String(k), eval.String(v)))
			}
			return model_starlark.NewStructFromDict[object.LocalReference, model_core.ReferenceMetadata](nil, map[string]any{
				"entries": d,
			})
		}

		contents, err := model_starlark.NewDepsetContents[object.LocalReference, model_core.ReferenceMetadata](
			thread,
			[]eval.Value{
				newStruct(map[string]string{"FOO": "1"}),
				newStruct(map[string]string{"FOO": "1"}),
				newStruct(map[string]string{"FOO": "2"}),
				newStruct(nil),
			},
			nil,
			model_starlark_pb.Depset_DEFAULT,
		)
		require.NoError(t, err)
		list, err := contents.ToList(thread)
		require.NoError(t, err)
		require.Len(t, list, 3)
	})
}

func TestDepsetTransitiveOrder(t *testing.T) {
	thread := newTestThread(t)
	options := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.NoopReferenceMetadata]{
		Context:                  t.Context(),
		ObjectEncoder:            model_encoding.NewChainedDeterministicBinaryEncoder(nil),
		ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, object.SHA256V1ReferenceFormat)),
	}

	const (
		defaultOrder = model_starlark_pb.Depset_DEFAULT
		preorder     = model_starlark_pb.Depset_PREORDER
		postorder    = model_starlark_pb.Depset_POSTORDER
	)
	one := []eval.Value{eval.String("a")}
	two := []eval.Value{eval.String("a"), eval.String("b")}
	for _, tc := range []struct {
		name         string
		elements     []eval.Value
		parentOrder  model_starlark_pb.Depset_Order
		childOrder   model_starlark_pb.Depset_Order
		incompatible bool
	}{
		{"EmptyChild", nil, postorder, preorder, false},
		{"DefaultChild", one, postorder, defaultOrder, false},
		{"DefaultParent", one, defaultOrder, preorder, false},
		{"SameOrder", one, preorder, preorder, false},
		{"IncompatibleSingleton", one, postorder, preorder, true},
		{"IncompatibleMultiple", two, postorder, preorder, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contents, err := model_starlark.NewDepsetContents[object.LocalReference, model_core.NoopReferenceMetadata](thread, tc.elements, nil, tc.childOrder)
			require.NoError(t, err)
			child := model_starlark.NewDepset(contents, func() []byte { return []byte{1} })

			check := func(t *testing.T, transitive *model_starlark.Depset[object.LocalReference, model_core.NoopReferenceMetadata]) {
				_, err := model_starlark.NewDepsetContents(thread, nil, []*model_starlark.Depset[object.LocalReference, model_core.NoopReferenceMetadata]{transitive}, tc.parentOrder)
				if tc.incompatible {
					require.EqualError(t, err, "depsets have incompatible orders")
				} else {
					require.NoError(t, err)
				}
			}
			t.Run("New", func(t *testing.T) {
				check(t, child)
			})
			t.Run("Restored", func(t *testing.T) {
				encoded, err := encodeValueView(child.EncodeValue(thread, nil, nil, options))
				require.NoError(t, err)
				restored, err := model_starlark.DecodeValue[object.LocalReference, model_core.NoopReferenceMetadata](thread, encoded.Decay(), nil)
				require.NoError(t, err)
				check(t, restored.(*model_starlark.Depset[object.LocalReference, model_core.NoopReferenceMetadata]))
			})
		})
	}
}

func TestStructPartialHash(t *testing.T) {
	thread := eval.NewThread(t.Context(), eval.Universe())
	newStruct := func(name string) eval.Value {
		return model_starlark.NewStructFromDict[object.LocalReference, model_core.ReferenceMetadata](nil, map[string]any{
			"entries": eval.NewDict(),
			"name":    eval.String(name),
		})
	}
	partialHash := func(v eval.Value) uint32 {
		h, err := eval.PartialHash(thread, v)
		require.NoError(t, err)
		return h
	}

	// Even though the "entries" field is unhashable, the "name"
	// field should still contribute to the hash.
	require.Equal(t, partialHash(newStruct("a")), partialHash(newStruct("a")))
	require.NotEqual(t, partialHash(newStruct("a")), partialHash(newStruct("b")))
}
