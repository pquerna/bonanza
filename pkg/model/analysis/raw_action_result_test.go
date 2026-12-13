package analysis_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"iter"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_analysis "bonanza.build/pkg/model/analysis"
	model_core "bonanza.build/pkg/model/core"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_filesystem_pb "bonanza.build/pkg/proto/model/filesystem"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"go.uber.org/mock/gomock"
)

// newTestWorkerResult creates a Result message, as returned by a
// worker, that has the provided exit code and outputs, and fields that
// differ between runs set to values that are specific to the worker
// thread that ran the action.
func newTestWorkerResult(
	exitCode int64,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
	thread string,
	userTime time.Duration,
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
		return (&model_command_pb.ResultBuilder{}).
			SetExitCode(exitCode).
			SetOutputsReference(attachObject(patcher, outputs).Build()).
			SetAuxiliaryMetadata(protorecord.BuildRepeatedMessage(
				wellknown.NewAnyBuilderFromProto(util.Must(anypb.New(durationpb.New(userTime)))).Build(),
			)).
			SetWorkerId(protorecord.BuildRepeatedMessage(
				(&model_command_pb.WorkerIdPropertyBuilder{}).
					SetKey("thread").
					SetValue(thread).
					Build(),
			)).
			SetLogTimings(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogTimingBuilder{}).
					SetTotalDelay(wellknown.NewDurationBuilderFromProto(durationpb.New(userTime)).Build()).
					Build(),
			)).
			Build()
	})
}

// newTestFailedWorkerResult creates a Result message, as returned by a
// worker, for an action that failed with the provided status.
func newTestFailedWorkerResult(
	s *status.Status,
	outputs model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]],
) model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]] {
	return newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ResultView] {
		return (&model_command_pb.ResultBuilder{}).
			SetStatus(wellknown.NewStatusBuilderFromProto(s.Proto()).Build()).
			SetOutputsReference(attachObject(patcher, outputs).Build()).
			Build()
	})
}

func TestComputeRawActionResultValue(t *testing.T) {
	ctrl, ctx := gomock.WithContext(context.Background(), t)
	bct := newBaseComputerTester(ctrl)

	platformPrivateKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	platformPKIXPublicKey, err := x509.MarshalPKIXPublicKey(platformPrivateKey.PublicKey())
	require.NoError(t, err)

	actionEncodersValue := newBuilderView[model_analysis_pb.ActionEncoders_ValueView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.ActionEncoders_ValueBuilder {
		return (&model_analysis_pb.ActionEncoders_ValueBuilder{}).
			SetActionEncoders(protorecord.BuildRepeatedMessage[model_encoding_pb.BinaryEncoderView]())
	})
	actionEncoders, err := bct.computer.ComputeActionEncodersObject(actionEncodersValue)
	require.NoError(t, err)

	command := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.CommandView] {
		return (&model_command_pb.CommandBuilder{}).SetWorkingDirectory("work").Build()
	})
	action := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.ActionView] {
		return (&model_command_pb.ActionBuilder{}).
			SetCommandReference(attachObject(patcher, command).Build()).
			SetInputRootReference((&model_filesystem_pb.DirectoryReferenceBuilder{}).Build()).
			Build()
	})
	key := newBuilderView[model_analysis_pb.RawActionResult_KeyView](func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) *model_analysis_pb.RawActionResult_KeyBuilder {
		return (&model_analysis_pb.RawActionResult_KeyBuilder{}).
			SetExecuteRequest((&model_analysis_pb.ExecuteRequestBuilder{}).
				SetPlatformPkixPublicKey(platformPKIXPublicKey).
				SetActionReference(attachObject(patcher, action).Build()).
				Build())
	})

	outputs := newObject(func(patcher *model_core.ReferencePatcher[model_core.CreatedObjectTree]) protorecord.Built[model_command_pb.OutputsView] {
		return (&model_command_pb.OutputsBuilder{}).
			SetLogs(protorecord.BuildRepeatedMessage(
				(&model_command_pb.LogBuilder{}).SetName("stdout").Build(),
			)).
			Build()
	})

	// computeWithTester runs ComputeRawActionResultValue() against
	// the provided BaseComputer. If workerResult is not nil, the
	// action is expected to run, completing with the provided
	// Result.
	computeWithTester := func(t *testing.T, bct *baseComputerTester, workerResult *model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree] {
		e := NewMockRawActionResultEnvironmentForTesting(ctrl)
		e.EXPECT().GetActionEncodersValue(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncodersValue).AnyTimes()
		e.EXPECT().GetActionEncodersObject(eqKey(&model_analysis_pb.ActionEncoders_KeyBuilder{})).
			Return(actionEncoders, true).AnyTimes()
		capturer := createdObjectTreeCapturer{}
		e.EXPECT().CaptureCreatedObject(gomock.Any(), gomock.Any()).
			DoAndReturn(capturer.CaptureCreatedObject).AnyTimes()
		e.EXPECT().CaptureExistingObject(gomock.Any()).
			DoAndReturn(capturer.CaptureExistingObject).AnyTimes()
		e.EXPECT().ReferenceObject(gomock.Any()).
			DoAndReturn(capturer.ReferenceObject).AnyTimes()
		e.EXPECT().ReportRawActionResultProgress(gomock.Any()).AnyTimes()

		if workerResult != nil {
			bct.executionClient.EXPECT().RunAction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(
					ctx context.Context,
					platformECDHPublicKey *ecdh.PublicKey,
					action *model_executewithstorage.Action[model_core.CreatedObjectTree],
					actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
					result **model_core.Decodable[model_core.CreatedObjectTree],
					errOut *error,
				) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]] {
					return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[model_core.CreatedObjectTree]]) bool) {
						resultReference := model_core.CopyDecodable(*workerResult, model_core.CreatedObjectTree(workerResult.Value))
						*result = &resultReference
					}
				})
		}

		value, err := bct.computer.ComputeRawActionResultValue(ctx, key, e)
		require.NoError(t, err)
		return model_core.Unpatch(capturer, model_core.BuildPatched(value)).Decay()
	}

	// computeWithWorkerResult runs ComputeRawActionResultValue()
	// without an action cache, letting the action complete with the
	// provided Result.
	computeWithWorkerResult := func(t *testing.T, workerResult model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]) model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree] {
		return computeWithTester(t, bct, &workerResult)
	}

	// readResult returns the Result message that is referenced by a
	// RawActionResult value.
	readResult := func(t *testing.T, value model_core.Message[model_analysis_pb.RawActionResult_ValueView, model_core.CreatedObjectTree]) model_core.Message[model_command_pb.ResultView, model_core.CreatedObjectTree] {
		result, err := model_parser.Dereference(ctx, actionEncoders.Readers.CommandResult, model_core.Nested(value, value.Message.GetResultReference()))
		require.NoError(t, err)
		return result
	}

	t.Run("WorkerMetadataIsNotStored", func(t *testing.T) {
		// Two runs of the same action that produced the same
		// outcome, but ran on different worker threads and
		// consumed different amounts of resources, should yield
		// the same value. Otherwise everything that depends on
		// the action would need to be recomputed.
		value1 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "1", time.Second))
		value2 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "2", 2*time.Second))

		require.Equal(t, value1.Message.Raw(), value2.Message.Raw())
		result1 := readResult(t, value1)
		result2 := readResult(t, value2)
		reference1, err := model_core.FlattenDecodableReference(model_core.Nested(value1, value1.Message.GetResultReference()))
		require.NoError(t, err)
		reference2, err := model_core.FlattenDecodableReference(model_core.Nested(value2, value2.Message.GetResultReference()))
		require.NoError(t, err)
		require.Equal(t, reference1.Value.GetLocalReference(), reference2.Value.GetLocalReference())
		require.Equal(t, reference1.GetDecodingParameters(), reference2.GetDecodingParameters())

		require.Equal(t, int64(0), result1.Message.GetExitCode())
		require.Empty(t, result1.Message.GetAuxiliaryMetadata().ToSlice())
		require.Empty(t, result1.Message.GetWorkerId().ToSlice())
		require.Empty(t, result1.Message.GetLogTimings().ToSlice())
		require.Empty(t, result2.Message.GetWorkerId().ToSlice())

		outputsReference, err := model_core.FlattenDecodableReference(model_core.Nested(result1, result1.Message.GetOutputsReference()))
		require.NoError(t, err)
		require.Equal(t, outputs.Value.GetLocalReference(), outputsReference.Value.GetLocalReference())
	})

	t.Run("DifferentOutcome", func(t *testing.T) {
		// Results that differ in their outcome must remain
		// distinguishable.
		value1 := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "1", time.Second))
		value2 := computeWithWorkerResult(t, newTestWorkerResult(1, outputs, "1", time.Second))

		reference1, err := model_core.FlattenDecodableReference(model_core.Nested(value1, value1.Message.GetResultReference()))
		require.NoError(t, err)
		reference2, err := model_core.FlattenDecodableReference(model_core.Nested(value2, value2.Message.GetResultReference()))
		require.NoError(t, err)
		require.NotEqual(t, reference1.Value.GetLocalReference(), reference2.Value.GetLocalReference())
		require.Equal(t, int64(1), readResult(t, value2).Message.GetExitCode())
	})

	t.Run("ActionCache", func(t *testing.T) {
		// When an action cache is used, the result that is
		// stored in the cache should also only contain the
		// outcome of the action. A cache hit should yield the
		// same value as running the action.
		actionCache := &fakeActionCache{}
		bctWithCache := newBaseComputerTesterWithActionCache(ctrl, actionCache)
		workerResult := newTestWorkerResult(0, outputs, "1", time.Second)
		valueMiss := computeWithTester(t, bctWithCache, &workerResult)
		require.Len(t, actionCache.results, 1)
		valueHit := computeWithTester(t, bctWithCache, nil)
		valueFresh := computeWithWorkerResult(t, newTestWorkerResult(0, outputs, "2", 2*time.Second))

		referenceMiss, err := model_core.FlattenDecodableReference(model_core.Nested(valueMiss, valueMiss.Message.GetResultReference()))
		require.NoError(t, err)
		referenceHit, err := model_core.FlattenDecodableReference(model_core.Nested(valueHit, valueHit.Message.GetResultReference()))
		require.NoError(t, err)
		referenceFresh, err := model_core.FlattenDecodableReference(model_core.Nested(valueFresh, valueFresh.Message.GetResultReference()))
		require.NoError(t, err)
		require.Equal(t, referenceMiss.Value.GetLocalReference(), referenceHit.Value.GetLocalReference())
		require.Equal(t, referenceMiss.Value.GetLocalReference(), referenceFresh.Value.GetLocalReference())
		require.Equal(t, referenceMiss.GetDecodingParameters(), referenceHit.GetDecodingParameters())

		for _, cachedResultReference := range actionCache.results {
			require.Equal(t, referenceMiss.Value.GetLocalReference(), cachedResultReference.Value.GetLocalReference())
			cachedResult, err := actionEncoders.Readers.CommandResult.ReadObject(ctx, cachedResultReference)
			require.NoError(t, err)
			require.Empty(t, cachedResult.Message.GetWorkerId().ToSlice())
			require.Empty(t, cachedResult.Message.GetAuxiliaryMetadata().ToSlice())
			require.Empty(t, cachedResult.Message.GetLogTimings().ToSlice())
		}
	})

	t.Run("ActionCacheOnlyStoresSuccesses", func(t *testing.T) {
		// Only results of actions that completed with status
		// OK and exit code zero should be stored in the action
		// cache. Results of actions that failed should be
		// returned to the caller, but running the action again
		// should cause it to be executed once more, as the
		// failure may have been transient.
		for name, tc := range map[string]struct {
			workerResult     model_core.Decodable[model_core.CreatedObject[model_core.CreatedObjectTree]]
			expectedCode     codes.Code
			expectedExitCode int64
		}{
			"NonZeroExitCode": {newTestWorkerResult(1, outputs, "1", time.Second), codes.OK, 1},
			"Timeout":         {newTestFailedWorkerResult(status.New(codes.DeadlineExceeded, "Command execution timed out"), outputs), codes.DeadlineExceeded, 0},
			"InputsMissing":   {newTestFailedWorkerResult(status.New(codes.NotFound, "Failed to read action"), outputs), codes.NotFound, 0},
		} {
			t.Run(name, func(t *testing.T) {
				actionCache := &fakeActionCache{}
				bctWithCache := newBaseComputerTesterWithActionCache(ctrl, actionCache)
				value1 := computeWithTester(t, bctWithCache, &tc.workerResult)
				require.Empty(t, actionCache.results)
				value2 := computeWithTester(t, bctWithCache, &tc.workerResult)
				require.Empty(t, actionCache.results)
				require.Equal(t, value1.Message.Raw(), value2.Message.Raw())

				result := readResult(t, value1)
				require.Equal(t, tc.expectedCode, status.FromProto(result.Message.GetStatus().ToProto()).Code())
				require.Equal(t, tc.expectedExitCode, result.Message.GetExitCode())
			})
		}
	})
}

// fakeActionCache is a simple in-memory implementation of ActionCache,
// keyed by the reference of the action.
type fakeActionCache struct {
	results map[object.LocalReference]model_core.Decodable[model_core.CreatedObjectTree]
}

func (ac *fakeActionCache) GetActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *model_executewithstorage.Action[model_core.CreatedObjectTree], actionAdditionalData *encryptedaction_pb.Action_AdditionalData) (*model_core.Decodable[model_core.CreatedObjectTree], bool, error) {
	resultReference, ok := ac.results[action.Reference.Value.GetLocalReference()]
	if !ok {
		return nil, false, nil
	}
	return &resultReference, true, nil
}

func (ac *fakeActionCache) UpdateActionResult(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *model_executewithstorage.Action[model_core.CreatedObjectTree], actionAdditionalData *encryptedaction_pb.Action_AdditionalData, resultReference *model_core.Decodable[model_core.CreatedObjectTree]) error {
	if ac.results == nil {
		ac.results = map[object.LocalReference]model_core.Decodable[model_core.CreatedObjectTree]{}
	}
	ac.results[action.Reference.Value.GetLocalReference()] = *resultReference
	return nil
}

var _ model_analysis.RawActionResultEnvironmentForTesting = (*MockRawActionResultEnvironmentForTesting)(nil)
