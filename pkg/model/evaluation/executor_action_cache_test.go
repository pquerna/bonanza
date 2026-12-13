package evaluation_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"sync"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/buffered"
	model_encoding "bonanza.build/pkg/model/encoding"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	model_parser "bonanza.build/pkg/model/parser"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_chunking_pb "bonanza.build/pkg/proto/model/chunking"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	remoteworker_pb "bonanza.build/pkg/proto/remoteworker"
	dag_pb "bonanza.build/pkg/proto/storage/dag"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	eviction_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/eviction"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// executorTestDownloader is an in-memory object store from which the
// executor downloads the evaluation action.
type executorTestDownloader struct {
	objects map[object.LocalReference]*object.Contents
}

func (d *executorTestDownloader) DownloadObject(ctx context.Context, reference object.GlobalReference) (*object.Contents, error) {
	contents, ok := d.objects[reference.LocalReference]
	if !ok {
		return nil, status.Error(codes.NotFound, "Object not found")
	}
	return contents, nil
}

// executorTestTagResolver records the keys of all tags that are
// resolved, and reports that none of them exist.
type executorTestTagResolver struct {
	lock sync.Mutex
	keys []tag.Key
}

func (r *executorTestTagResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	r.lock.Lock()
	r.keys = append(r.keys, key)
	r.lock.Unlock()
	return tag.SignedValue{}, false, status.Error(codes.NotFound, "Tag not found")
}

// executorTestUploaderClient is a DAG uploader that completes the
// handshake, and accepts no further DAGs. As the evaluations performed
// by this test request no keys, no objects need to be uploaded.
type executorTestUploaderClient struct{}

func (executorTestUploaderClient) UploadDags(ctx context.Context, opts ...grpc.CallOption) (dag_pb.Uploader_UploadDagsClient, error) {
	return &executorTestUploadDagsClient{ctx: ctx}, nil
}

type executorTestUploadDagsClient struct {
	grpc.ClientStream
	ctx              context.Context
	sentHandshake    bool
	receivedRequests int
}

func (c *executorTestUploadDagsClient) Send(request *dag_pb.UploadDagsRequest) error {
	c.receivedRequests++
	return nil
}

func (c *executorTestUploadDagsClient) Recv() (*dag_pb.UploadDagsResponse, error) {
	if !c.sentHandshake {
		c.sentHandshake = true
		return dag_pb.UploadDagsResponse_builder{
			Handshake: dag_pb.UploadDagsResponse_Handshake_builder{
				MaximumUnfinalizedDagsCount: 1,
			}.Build(),
		}.Build(), nil
	}
	<-c.ctx.Done()
	return nil, c.ctx.Err()
}

func (*executorTestUploadDagsClient) CloseSend() error {
	return nil
}

// executorTestComputerFactory looks up the result of a fixed action in
// the action cache that is provided by the executor, so that the test
// can observe the key that is used.
type executorTestComputerFactory struct {
	platformECDHPublicKey *ecdh.PublicKey
	actionEncoders        protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView]
}

func (f *executorTestComputerFactory) NewComputer(
	namespace object.Namespace,
	parsedObjectPoolIngester *model_parser.ParsedObjectPoolIngester[buffered.Reference],
	objectExporter model_core.ObjectExporter[buffered.Reference, object.LocalReference],
	chunkingParameters chunking.Parameters,
	credentialGrant []byte,
	actionCache model_executewithstorage.ActionCache[buffered.Reference],
) evaluation.Computer[buffered.Reference, *model_core.LeakCheckingReferenceMetadata[buffered.ReferenceMetadata]] {
	if actionCache == nil {
		panic("executor did not provide an action cache")
	}
	if _, found, err := actionCache.GetActionResult(
		context.Background(),
		f.platformECDHPublicKey,
		&model_executewithstorage.Action[buffered.Reference]{
			Encoders: f.actionEncoders,
			Type:     actionCacheTestActionType,
		},
		encryptedaction_pb.Action_AdditionalData_builder{
			ExecutionTimeout: &durationpb.Duration{Seconds: 60},
		}.Build(),
	); err != nil || found {
		panic("unexpected result from action cache")
	}
	// No keys are requested, meaning the computer is never called.
	return nil
}

func TestExecutorActionCache(t *testing.T) {
	// The executor creates an action cache that it provides to the
	// computer factory. The keys of its entries should not depend
	// on parameters that only affect the shape of the evaluation
	// graph, such as the hoisting limit and chunking parameters.
	// They should depend on the key that is used to sign tags, as
	// this determines which entries are trusted.
	ctx := context.Background()
	referenceFormat := object.SHA256V1ReferenceFormat
	binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)
	evaluationEncoders := model_core.MustBuildRepeatedMessage[model_encoding_pb.BinaryEncoderView, *model_encoding_pb.BinaryEncoderBuilder]()
	deterministicEncoder := util.Must(binaryEncoderFactory.NewDeterministicBinaryEncoder(evaluationEncoders, uint32(referenceFormat.GetMaximumObjectSizeBytes())))

	downloader := &executorTestDownloader{
		objects: map[object.LocalReference]*object.Contents{},
	}
	newEvaluationAction := func(minimumSizeBytes uint32) *model_executewithstorage.NamespacedAction {
		data := util.Must(protorecord.Marshal(
			(&model_evaluation_pb.ActionBuilder{}).
				SetChunkingParameters(
					(&model_chunking_pb.ParametersBuilder{}).
						SetMinimumSizeBytes(minimumSizeBytes).
						SetHorizonSizeBytes(4 * minimumSizeBytes).
						Build(),
				).
				Build(),
		))
		encodedData, decodingParameters, err := deterministicEncoder.EncodeBinary(data, 0)
		require.NoError(t, err)
		contents, err := referenceFormat.NewContents(object.OutgoingReferencesList[object.LocalReference]{}, encodedData)
		require.NoError(t, err)
		downloader.objects[contents.GetLocalReference()] = contents
		actionReference, err := model_core.NewDecodable(contents.GetLocalReference(), decodingParameters)
		require.NoError(t, err)
		return &model_executewithstorage.NamespacedAction{
			Namespace: object.Namespace{
				InstanceName:    util.Must(object.NewInstanceName("hello")),
				ReferenceFormat: referenceFormat,
			},
			Action: model_executewithstorage.Action[object.LocalReference]{
				Reference: &actionReference,
				Encoders:  evaluationEncoders,
				Type:      util.Must(protorecord.NewKey(model_evaluation_pb.ActionView{}.Type())),
			},
		}
	}

	platformPrivateKey, err := ecdh.X25519().NewPrivateKey(make([]byte, 32))
	require.NoError(t, err)
	computerFactory := &executorTestComputerFactory{
		platformECDHPublicKey: platformPrivateKey.PublicKey(),
		actionEncoders:        evaluationEncoders,
	}

	// execute runs an evaluation that requests no keys, and returns
	// the key that the computer used to look up an action.
	execute := func(t *testing.T, signatureSeed byte, maximumHoistedDependenciesCount uint32, action *model_executewithstorage.NamespacedAction) tag.Key {
		tagResolver := &executorTestTagResolver{}
		executor := evaluation.NewExecutor(
			downloader,
			computerFactory,
			evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[buffered.Reference, buffered.ReferenceMetadata](1),
			model_parser.NewParsedObjectPool(eviction.NewLRUSet[model_parser.ParsedObjectEvictionKey](), 100, 1<<20),
			executorTestUploaderClient{},
			object.NewLimit(object_pb.Limit_builder{Count: 1000, SizeBytes: 1 << 20}.Build()),
			eviction_pb.CacheReplacementPolicy_LEAST_RECENTLY_USED,
			tagResolver,
			ed25519.NewKeyFromSeed(bytes.Repeat([]byte{signatureSeed}, ed25519.SeedSize)),
			/* uploadConcurrency = */ 1,
			/* cacheLookupResultIndirectionMaximumAge = */ time.Hour,
			maximumHoistedDependenciesCount,
			binaryEncoderFactory,
			clock.SystemClock,
			analysisRegistry,
			/* fanOutClient = */ nil,
		)
		_, _, resultCode, err := executor.Execute(ctx, action, time.Minute, make(chan *model_core.Decodable[object.LocalReference], 10))
		require.NoError(t, err)
		require.Equal(t, remoteworker_pb.CurrentState_Completed_SUCCEEDED, resultCode)
		require.Len(t, tagResolver.keys, 1)
		return tagResolver.keys[0]
	}

	key := execute(t, 1, 10, newEvaluationAction(1024))
	t.Run("DifferentHoistingLimit", func(t *testing.T) {
		require.Equal(t, key, execute(t, 1, 20, newEvaluationAction(1024)))
	})
	t.Run("DifferentChunkingParameters", func(t *testing.T) {
		require.Equal(t, key, execute(t, 1, 10, newEvaluationAction(2048)))
	})
	t.Run("DifferentSignatureKey", func(t *testing.T) {
		// The signature public key is not only stored in the
		// tag key, but also part of the data from which its hash
		// is computed.
		require.NotEqual(t, key.Hash, execute(t, 2, 10, newEvaluationAction(1024)).Hash)
	})
}
