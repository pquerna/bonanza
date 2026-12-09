package starlark_test

import (
	"testing"

	"bonanza.build/pkg/label"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_starlark "bonanza.build/pkg/model/starlark"
	model_starlark_pb "bonanza.build/pkg/proto/model/starlark"
	object_pb "bonanza.build/pkg/proto/storage/object"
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

	t.Run("CyclicDepsetIncompatibleOrder", func(t *testing.T) {
		cyclicThread := newTestThread(t)
		encoder := model_encoding.NewChainedDeterministicBinaryEncoder(nil)
		store := &inMemoryObjectStore{objects: map[object.LocalReference]*object.Contents{}}
		filename := util.Must(label.NewCanonicalLabel("@@rules+//:defs.bzl"))
		encodingOptions := &model_starlark.ValueEncodingOptions[object.LocalReference, model_core.NoopReferenceMetadata]{
			CurrentFilename:          &filename,
			Context:                  t.Context(),
			ObjectEncoder:            encoder,
			ObjectCapturer:           store,
			ObjectChunkingParameters: util.Must(chunking.NewParameters(1024, 8*1024, util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1)))),
		}

		// Create a cyclic PREORDER depset with two distinct elements
		// so that its order is preserved as Depset_PREORDER.
		cyclicList := eval.NewList(nil)
		require.NoError(t, cyclicList.Append(cyclicThread, cyclicList))
		s1 := model_starlark.NewStructFromDict[object.LocalReference, model_core.NoopReferenceMetadata](nil, map[string]any{
			"k": eval.MakeInt(1),
			"l": cyclicList,
		})
		s2 := model_starlark.NewStructFromDict[object.LocalReference, model_core.NoopReferenceMetadata](nil, map[string]any{
			"k": eval.MakeInt(2),
			"l": cyclicList,
		})
		preorderContents, err := model_starlark.NewDepsetContents[object.LocalReference, model_core.NoopReferenceMetadata](
			cyclicThread,
			[]eval.Value{s1, s2},
			nil,
			model_starlark_pb.Depset_PREORDER,
		)
		require.NoError(t, err)
		idCounter := byte(0)
		preorderDepset := model_starlark.NewDepset(preorderContents, func() []byte {
			idCounter++
			return []byte{idCounter}
		})

		encoded, err := encodeValueView(model_starlark.EncodeValue(cyclicThread, preorderDepset, nil, nil, encodingOptions))
		require.NoError(t, err)
		require.Equal(t, model_starlark_pb.Value_Cyclic_case, encoded.Message.WhichKind())

		cyclicThread.SetLocal(model_starlark.ValueDecodingOptionsKey, &model_starlark.ValueDecodingOptions[object.LocalReference]{
			Readers: &model_starlark.ValueReaders[object.LocalReference]{
				ListView: newViewListReader[model_starlark_pb.ValueListView](store, encoder),
			},
		})
		decoded, err := model_starlark.DecodeValue[object.LocalReference, model_core.NoopReferenceMetadata](cyclicThread, encoded.Decay(), nil)
		require.NoError(t, err)
		decodedDepset := decoded.(*model_starlark.Depset[object.LocalReference, model_core.NoopReferenceMetadata])

		_, err = model_starlark.NewDepsetContents[object.LocalReference, model_core.NoopReferenceMetadata](
			cyclicThread,
			nil,
			[]*model_starlark.Depset[object.LocalReference, model_core.NoopReferenceMetadata]{decodedDepset},
			model_starlark_pb.Depset_POSTORDER,
		)
		require.EqualError(t, err, "depsets have incompatible orders")
	})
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
