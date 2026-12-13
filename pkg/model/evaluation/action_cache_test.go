package evaluation_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"iter"
	"math"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_executewithstorage_pb "bonanza.build/pkg/proto/model/executewithstorage"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/types/known/durationpb"
)

// actionCacheTestWorker is a fake worker that executes actions
// whose payload consists of two little endian uint32s: an action
// number and an input. The result object contains the action number
// multiplied by 1000, plus the input. It keeps track of the number of
// times each action is executed.
type actionCacheTestWorker struct {
	storage *cacheTestStorage

	lock       sync.Mutex
	executions map[uint32]int
}

func (w *actionCacheTestWorker) RunAction(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *model_executewithstorage.Action[object.LocalReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReferenceOut **model_core.Decodable[object.LocalReference],
	errOut *error,
) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]] {
	actionContents, err := w.storage.ReadObject(ctx, action.Reference.Value)
	if err != nil {
		*errOut = err
		return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]) bool) {}
	}
	payload := actionContents.Message
	n := binary.LittleEndian.Uint32(payload)
	input := binary.LittleEndian.Uint32(payload[4:])

	w.lock.Lock()
	w.executions[n]++
	w.lock.Unlock()

	resultReference := w.storage.putObject(binary.LittleEndian.AppendUint32(nil, n*1000+input))
	return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]) bool) {
		if !yield(remoteexecution.ExecutionUpdate[*model_core.Decodable[object.LocalReference]]{Stage: remoteexecution.ExecutionStageExecuting}) {
			return
		}
		decodableResultReference := util.Must(model_core.NewDecodable(resultReference, nil))
		*resultReferenceOut = &decodableResultReference
		*errOut = nil
	}
}

func (s *cacheTestStorage) putObject(payload []byte) object.LocalReference {
	contents := util.Must(object.SHA256V1ReferenceFormat.NewContents(object.OutgoingReferencesList[object.LocalReference]{}, payload))
	s.lock.Lock()
	s.objects[contents.GetLocalReference()] = contents
	s.lock.Unlock()
	return contents.GetLocalReference()
}

var actionCacheTestActionType = util.Must(protorecord.NewKey(messagetype_pb.NewType("test", messagetype_pb.NewMessage("Action"))))

func TestActionCacheIndependentOfGraphShape(t *testing.T) {
	// The evaluation cache is partitioned by the hoisting limit and
	// the chunking parameters, as these affect the shape of the
	// graphlets that are written into it. Changing them causes all
	// keys to be evaluated again. The results of actions should
	// nevertheless be obtained from the action result cache, which
	// is not partitioned by these parameters.
	ctx := context.Background()
	h := newCacheTestHarness(t)
	worker := &actionCacheTestWorker{
		storage:    h.storage,
		executions: map[uint32]int{},
	}
	platformPrivateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	actionEncoders := model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView](
		(&model_encoding_pb.BinaryEncoderBuilder{}).SetZstdCompressing((&wellknown.EmptyBuilder{}).Build()),
	)
	client := model_executewithstorage.NewCachingClient(
		worker,
		model_executewithstorage.NewTagBackedActionCache[object.LocalReference, model_core.ReferenceMetadata](
			h.storage,
			h.storage,
			object.SHA256V1ReferenceFormat,
			[]byte("signature public key"),
			actionEncoders,
			h.cacheKeyedEncoder,
			model_parser.NewParsedObjectReader(
				h.storage,
				model_parser.NewChainedObjectParser(
					model_parser.NewEncodedObjectParser[object.LocalReference](h.cacheKeyedEncoder),
					model_parser.NewProtoObjectParser[object.LocalReference, model_executewithstorage_pb.ActionResultCacheEntryView](),
				),
			),
		),
		/* prepareResult = */ nil,
		util.DefaultErrorLogger,
	)

	// Keys for which overrides are provided.
	const keyA, keyB = 1, 2
	// Keys that execute an action, depending on key A.
	const keyAction1, keyAction2, keyAction3 = 10, 11, 12
	// Keys that combine the results of actions.
	const keyMiddle, keyRoot = 50, 100

	runAction := func(n uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			input, ok := get(keyA)
			if !ok {
				return 0, false
			}
			actionReference := h.storage.putObject(binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, n), input))
			decodableActionReference := util.Must(model_core.NewDecodable(actionReference, nil))
			var resultReference *model_core.Decodable[object.LocalReference]
			var errRun error
			for range client.RunAction(
				ctx,
				platformPrivateKey.PublicKey(),
				&model_executewithstorage.Action[object.LocalReference]{
					Reference: &decodableActionReference,
					Encoders:  actionEncoders,
					Type:      actionCacheTestActionType,
				},
				encryptedaction_pb.Action_AdditionalData_builder{
					ExecutionTimeout: &durationpb.Duration{Seconds: 60},
				}.Build(),
				&resultReference,
				&errRun,
			) {
			}
			require.NoError(t, errRun)
			require.NotNil(t, resultReference)
			result, err := h.storage.ReadObject(ctx, resultReference.Value)
			require.NoError(t, err)
			return binary.LittleEndian.Uint32(result.Message), true
		}
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyAction1: runAction(1),
		keyAction2: runAction(2),
		keyAction3: runAction(3),
		keyMiddle: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v1, ok1 := get(keyAction1)
			v2, ok2 := get(keyAction2)
			return v1 + v2, ok1 && ok2
		},
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			vMiddle, okMiddle := get(keyMiddle)
			v3, ok3 := get(keyAction3)
			b, okB := get(keyB)
			return vMiddle + v3 + b, okMiddle && ok3 && okB
		},
	}

	type graphShape struct {
		maximumHoistedDependenciesCount int
		chunkingParameters              chunking.Parameters
		actionTagKeyReference           object.LocalReference
	}
	shapeA := graphShape{
		maximumHoistedDependenciesCount: math.MaxInt,
		chunkingParameters:              testChunkingParameters,
		actionTagKeyReference:           object.MustNewSHA256V1LocalReference("1111111111111111111111111111111111111111111111111111111111111111", 100, 0, 0, 0),
	}
	shapeB := graphShape{
		maximumHoistedDependenciesCount: 1,
		chunkingParameters:              util.Must(chunking.NewParameters(1<<12, 8<<12, object.SHA256V1ReferenceFormat)),
		actionTagKeyReference:           object.MustNewSHA256V1LocalReference("2222222222222222222222222222222222222222222222222222222222222222", 100, 0, 0, 0),
	}
	actionKeys := []uint32{keyAction1, keyAction2, keyAction3}

	for i, step := range []struct {
		shape                  graphShape
		a, b                   uint32
		expectEvaluationHit    bool
		expectActionExecutions map[uint32]int
	}{
		// Initial build. All actions need to be executed.
		{shape: shapeA, a: 7, b: 1, expectEvaluationHit: false, expectActionExecutions: map[uint32]int{1: 1, 2: 1, 3: 1}},
		// Different hoisting limit and chunking parameters. All
		// keys are evaluated again, but no actions are executed.
		{shape: shapeB, a: 7, b: 1, expectEvaluationHit: false, expectActionExecutions: map[uint32]int{1: 1, 2: 1, 3: 1}},
		// Repeating either build yields hits in the evaluation
		// cache, including the graphlets that were written by
		// the build that obtained action results from the cache.
		{shape: shapeB, a: 7, b: 1, expectEvaluationHit: true, expectActionExecutions: map[uint32]int{1: 1, 2: 1, 3: 1}},
		{shape: shapeA, a: 7, b: 1, expectEvaluationHit: true, expectActionExecutions: map[uint32]int{1: 1, 2: 1, 3: 1}},
		// Changing a key that the actions depend on causes them
		// to be executed again.
		{shape: shapeB, a: 8, b: 1, expectEvaluationHit: false, expectActionExecutions: map[uint32]int{1: 2, 2: 2, 3: 2}},
		{shape: shapeA, a: 8, b: 1, expectEvaluationHit: false, expectActionExecutions: map[uint32]int{1: 2, 2: 2, 3: 2}},
		// Changing a key that no action depends on causes keys
		// above the actions to be evaluated again, but no
		// actions to be executed.
		{shape: shapeA, a: 8, b: 2, expectEvaluationHit: false, expectActionExecutions: map[uint32]int{1: 2, 2: 2, 3: 2}},
	} {
		h.maximumHoistedDependenciesCount = step.shape.maximumHoistedDependenciesCount
		h.chunkingParameters = step.shape.chunkingParameters
		h.actionTagKeyReference = step.shape.actionTagKeyReference
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: step.a, keyB: step.b}, keyRoot)
		require.Equal(t, 6000+3*step.a+step.b, value, "step %d", i)
		if step.expectEvaluationHit {
			require.Zero(t, evaluations[keyRoot], "step %d", i)
			for _, key := range actionKeys {
				require.Zero(t, evaluations[key], "step %d, key %d", i, key)
			}
		} else {
			require.NotZero(t, evaluations[keyRoot], "step %d", i)
		}
		if i == 1 {
			// The change in graph shape requires actions to
			// be evaluated again, as the evaluation cache
			// is partitioned by graph shape.
			for _, key := range actionKeys {
				require.NotZero(t, evaluations[key], "step %d, key %d", i, key)
			}
		}
		worker.lock.Lock()
		require.Equal(t, step.expectActionExecutions, worker.executions, "step %d", i)
		worker.lock.Unlock()
	}
}
