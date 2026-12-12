package evaluation

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"iter"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	remoteexecution_pb "bonanza.build/pkg/proto/remoteexecution"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/remoteexecution"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// capturingFanOutClient is a remoteexecution.Client that records what
// RemoteFanOutBatchRunner passes to the client besides the action
// itself, which is encrypted before it is sent.
type capturingFanOutClient struct {
	platformPublicKeys []*ecdh.PublicKey
	additionalData     []*encryptedaction_pb.Action_AdditionalData
}

func (c *capturingFanOutClient) RunAction(ctx context.Context, platformECDHPublicKey *ecdh.PublicKey, action *model_executewithstorage.Action[buffered.Reference], actionAdditionalData *encryptedaction_pb.Action_AdditionalData, result **model_core.Decodable[buffered.Reference], errOut *error) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[buffered.Reference]]] {
	c.platformPublicKeys = append(c.platformPublicKeys, platformECDHPublicKey)
	c.additionalData = append(c.additionalData, actionAdditionalData)
	return func(func(remoteexecution.ExecutionUpdate[*model_core.Decodable[buffered.Reference]]) bool) {}
}

// capturingExecutionClient is an ExecutionClient that records the
// requests sent to the scheduler.
type capturingExecutionClient struct {
	requests []*remoteexecution_pb.ExecuteRequest
}

func (c *capturingExecutionClient) Execute(ctx context.Context, in *remoteexecution_pb.ExecuteRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse], error) {
	c.requests = append(c.requests, in)
	return nil, status.Error(codes.Unavailable, "Not connected")
}

func (*capturingExecutionClient) WaitExecution(ctx context.Context, in *remoteexecution_pb.WaitExecutionRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[remoteexecution_pb.ExecuteResponse], error) {
	return nil, status.Error(codes.Unimplemented, "Not implemented")
}

// TestFanOutSchedulerVisibleData (P12) checks that no value derived from
// the keys of a task reaches the scheduler (storage exposure review,
// FO-4 and FO-5). The parts of a task's action that the scheduler can
// read are the platform's public key, the client's certificate chain,
// the nonce and the additional data. They must be identical for two
// batches that only differ in their keys, and the additional data must
// not carry a stable fingerprint. Everything else is encrypted.
func TestFanOutSchedulerVisibleData(t *testing.T) {
	ctx := context.Background()

	pool := buffered.NewObjectPool(object.NewLimit(object_pb.Limit_builder{
		Count:     1000,
		SizeBytes: 1 << 20,
	}.Build()), eviction.NewLRUSet[object.LocalReference]())
	objectManager := buffered.NewObjectManager(pool)
	encoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(bytes.Repeat([]byte{0x42}, 32), nil))
	platformPrivateKey := util.Must(ecdh.X25519().GenerateKey(rand.Reader))

	client := &capturingFanOutClient{}
	runner := &RemoteFanOutBatchRunner{
		client:            client,
		builderPublicKey:  platformPrivateKey.PublicKey(),
		objectManager:     objectManager,
		actionWriter:      model_core.NewMessageObjectWriter[buffered.ReferenceMetadata, model_evaluation_pb.ActionView](object.SHA256V1ReferenceFormat, encoder),
		coordinatorAction: model_core.NewSimpleMessage[buffered.Reference](protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).Build())),
	}
	newKey := func(value string) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, buffered.Reference] {
		return model_core.NewSimpleTopLevelMessage[buffered.Reference](model_core.PackAny(
			wellknown.StringValueView{}.Type(),
			wellknown.NewStringValueBuilderFromProto(wrapperspb.String(value)),
		))
	}
	for _, keys := range [][]string{{"a"}, {"b", "c"}} {
		batch := FanOutBatch[buffered.Reference]{}
		for _, key := range keys {
			batch.Keys = append(batch.Keys, newKey(key))
		}
		_, err := runner.RunBatch(ctx, batch)
		require.NoError(t, err)
	}

	// What the runner passes to the client besides the action.
	require.Len(t, client.platformPublicKeys, 2)
	require.True(t, client.platformPublicKeys[0].Equal(client.platformPublicKeys[1]))
	require.True(t, proto.Equal(client.additionalData[0], client.additionalData[1]))
	require.Empty(t, client.additionalData[0].GetStableFingerprint())

	// What the client sends to the scheduler for two actions whose
	// plaintexts differ, given that data.
	executionClient := &capturingExecutionClient{}
	remoteClient := remoteexecution.NewRemoteClient(
		executionClient,
		util.Must(ecdh.X25519().GenerateKey(rand.Reader)),
		[][]byte{[]byte("certificate")},
	)
	for _, plaintext := range [][]byte{[]byte("action with key a"), []byte("action with keys b and c")} {
		var result []byte
		var err error
		for range remoteClient.RunAction(ctx, client.platformPublicKeys[0], plaintext, client.additionalData[0], &result, &err) {
		}
		require.Error(t, err)
	}
	require.Len(t, executionClient.requests, 2)
	visible := make([]*encryptedaction_pb.Action, 0, 2)
	for _, request := range executionClient.requests {
		action := proto.Clone(request.GetAction()).(*encryptedaction_pb.Action)
		require.NotEmpty(t, action.GetCiphertext())
		action.SetCiphertext(nil)
		visible = append(visible, action)
	}
	require.True(t, proto.Equal(visible[0], visible[1]), "Scheduler-visible parts of actions differ: %v and %v", visible[0], visible[1])
	require.Empty(t, visible[0].GetAdditionalData().GetStableFingerprint())
}
