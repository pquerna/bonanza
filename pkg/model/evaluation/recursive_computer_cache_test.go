package evaluation_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	"bonanza.build/pkg/model/chunking"
	model_core "bonanza.build/pkg/model/core"
	model_encoding "bonanza.build/pkg/model/encoding"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// cacheTestStorage is a simple in-memory implementation of an object
// store and tag store. It is used to test that results uploaded into
// the cache by one build can be used by subsequent builds.
type cacheTestStorage struct {
	lock    sync.Mutex
	objects map[object.LocalReference]*object.Contents
	tags    map[[sha256.Size]byte]object.LocalReference

	// The number of tags that were resolved, and the number of
	// those that were resolved successfully.
	tagResolves      int
	tagResolvesFound int
	// The number of tags that were updated.
	tagUpdates int
	// Tags that were resolved successfully since the last call to
	// collectGarbage().
	resolvedTags map[[sha256.Size]byte]struct{}
	// Tags that were updated since the last call to
	// collectGarbage().
	updatedTags map[[sha256.Size]byte]struct{}

	// If set, values of tags that are served as if they were held
	// by a tag resolver that caches results. They may differ from
	// the values in storage. Calls that request the cache to be
	// bypassed are served from storage.
	cachedTags map[[sha256.Size]byte]object.LocalReference

	// Number of times each tag was resolved successfully.
	tagResolvesFoundByKey map[[sha256.Size]byte]int

	// Number of upcoming reads of an object that should fail
	// with NotFound, even though the object is present.
	readFailures map[object.LocalReference]int

	// If set, called without the lock held after a tag has been
	// resolved successfully.
	afterResolveTag func(keyHash [sha256.Size]byte)

	// The decoding parameters with which objects were encoded by
	// the keyed encoder, indexed by the SHA-256 hash of their
	// encoded payload. Only LookupResult messages are encoded with
	// the keyed encoder. This permits tests to decode the objects
	// that tags refer to (see getLookupResultKind()).
	keyedDecodingParameters map[[sha256.Size]byte][]byte
}

func newCacheTestStorage() *cacheTestStorage {
	return &cacheTestStorage{
		objects:                 map[object.LocalReference]*object.Contents{},
		tags:                    map[[sha256.Size]byte]object.LocalReference{},
		keyedDecodingParameters: map[[sha256.Size]byte][]byte{},

		tagResolvesFoundByKey: map[[sha256.Size]byte]int{},
		readFailures:          map[object.LocalReference]int{},
	}
}

// clone returns a copy of the storage, so that two builds can start
// from the same state.
func (s *cacheTestStorage) clone() *cacheTestStorage {
	s.lock.Lock()
	defer s.lock.Unlock()
	c := newCacheTestStorage()
	for reference, contents := range s.objects {
		c.objects[reference] = contents
	}
	for keyHash, reference := range s.tags {
		c.tags[keyHash] = reference
	}
	for payloadHash, parameters := range s.keyedDecodingParameters {
		c.keyedDecodingParameters[payloadHash] = parameters
	}
	return c
}

// recordingKeyedEncoder is a KeyedBinaryEncoder that records the
// decoding parameters of every object it encodes in a
// cacheTestStorage.
type recordingKeyedEncoder struct {
	model_encoding.KeyedBinaryEncoder
	storage *cacheTestStorage
}

func (e recordingKeyedEncoder) EncodeBinary(buf []byte, offset int, parameters []byte) ([]byte, error) {
	encoded, err := e.KeyedBinaryEncoder.EncodeBinary(buf, offset, parameters)
	if err == nil {
		e.storage.lock.Lock()
		e.storage.keyedDecodingParameters[sha256.Sum256(encoded[offset:])] = slices.Clone(parameters)
		e.storage.lock.Unlock()
	}
	return encoded, err
}

// getKeyedDecodingParameters returns the decoding parameters of an
// object that was encoded by the keyed encoder. False is returned if
// the object does not exist, or was encoded by another encoder.
func (s *cacheTestStorage) getKeyedDecodingParameters(reference object.LocalReference) ([]byte, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	contents, ok := s.objects[reference]
	if !ok {
		return nil, false
	}
	parameters, ok := s.keyedDecodingParameters[sha256.Sum256(contents.GetPayload())]
	return parameters, ok
}

type cacheTestMetadata struct{}

func (cacheTestMetadata) Discard() {}

func (s *cacheTestStorage) CaptureCreatedObject(ctx context.Context, createdObject model_core.CreatedObject[model_core.ReferenceMetadata]) (model_core.ReferenceMetadata, error) {
	s.lock.Lock()
	s.objects[createdObject.Contents.GetLocalReference()] = createdObject.Contents
	s.lock.Unlock()
	return cacheTestMetadata{}, nil
}

func (*cacheTestStorage) CaptureExistingObject(reference object.LocalReference) model_core.ReferenceMetadata {
	return cacheTestMetadata{}
}

func (*cacheTestStorage) ReferenceObject(capturedObject model_core.MetadataEntry[model_core.ReferenceMetadata]) object.LocalReference {
	return capturedObject.LocalReference
}

func (s *cacheTestStorage) ReadObject(ctx context.Context, reference object.LocalReference) (model_core.Message[[]byte, object.LocalReference], error) {
	s.lock.Lock()
	contents, ok := s.objects[reference]
	if s.readFailures[reference] > 0 {
		s.readFailures[reference]--
		ok = false
	}
	s.lock.Unlock()
	if !ok {
		return model_core.Message[[]byte, object.LocalReference]{}, status.Error(codes.NotFound, "Object not found")
	}
	return model_core.NewRawMessage(contents), nil
}

func (s *cacheTestStorage) ResolveTag(ctx context.Context, keyHash [sha256.Size]byte) (object.LocalReference, error) {
	s.lock.Lock()
	s.tagResolves++
	if cacheControl := tag.CacheControlFromContext(ctx); cacheControl != nil && s.cachedTags != nil {
		if cacheControl.Bypass {
			delete(s.cachedTags, keyHash)
		} else if reference, ok := s.cachedTags[keyHash]; ok {
			cacheControl.ServedFromCache = true
			s.lock.Unlock()
			return reference, nil
		}
	}
	reference, ok := s.tags[keyHash]
	if !ok {
		s.lock.Unlock()
		return object.LocalReference{}, status.Error(codes.NotFound, "Tag not found")
	}
	s.tagResolvesFound++
	s.tagResolvesFoundByKey[keyHash]++
	if s.resolvedTags == nil {
		s.resolvedTags = map[[sha256.Size]byte]struct{}{}
	}
	s.resolvedTags[keyHash] = struct{}{}
	afterResolveTag := s.afterResolveTag
	s.lock.Unlock()
	if afterResolveTag != nil {
		afterResolveTag(keyHash)
	}
	return reference, nil
}

// collectGarbage simulates the expiration of leases. Objects are
// removed, unless they can be reached from a tag that was resolved or
// updated since the previous call. Tags are kept, but may refer to
// objects that no longer exist. The number of objects removed is
// returned.
func (s *cacheTestStorage) collectGarbage() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	reachable := map[object.LocalReference]struct{}{}
	var pending []object.LocalReference
	for keyHash := range s.resolvedTags {
		pending = append(pending, s.tags[keyHash])
	}
	for keyHash := range s.updatedTags {
		pending = append(pending, s.tags[keyHash])
	}
	for len(pending) > 0 {
		reference := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := reachable[reference]; ok {
			continue
		}
		reachable[reference] = struct{}{}
		if contents, ok := s.objects[reference]; ok {
			for i := 0; i < reference.GetDegree(); i++ {
				pending = append(pending, contents.GetOutgoingReference(i))
			}
		}
	}
	removed := 0
	for reference := range s.objects {
		if _, ok := reachable[reference]; !ok {
			delete(s.objects, reference)
			removed++
		}
	}
	s.resolvedTags = nil
	s.updatedTags = nil
	return removed
}

// copyFrom copies all objects and tags from another instance of
// cacheTestStorage, overwriting existing tags. This can be used to
// simulate the effects of a build running concurrently.
func (s *cacheTestStorage) copyFrom(other *cacheTestStorage) {
	other.lock.Lock()
	defer other.lock.Unlock()
	s.lock.Lock()
	defer s.lock.Unlock()
	for reference, contents := range other.objects {
		s.objects[reference] = contents
	}
	for keyHash, reference := range other.tags {
		s.tags[keyHash] = reference
	}
	for payloadHash, parameters := range other.keyedDecodingParameters {
		s.keyedDecodingParameters[payloadHash] = parameters
	}
}

func (s *cacheTestStorage) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference object.LocalReference) error {
	s.lock.Lock()
	s.tags[keyHash] = reference
	s.tagUpdates++
	if s.updatedTags == nil {
		s.updatedTags = map[[sha256.Size]byte]struct{}{}
	}
	s.updatedTags[keyHash] = struct{}{}
	s.lock.Unlock()
	return nil
}

// getGraphletHitIndexLookups returns the current value of the
// counter of lookups against the index of graphlet hits having a
// given outcome.
func getGraphletHitIndexLookups(t *testing.T, outcome string) float64 {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, metricFamily := range metricFamilies {
		if metricFamily.GetName() == "bonanza_evaluation_graphlet_hit_index_lookups_total" {
			for _, metric := range metricFamily.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "outcome" && label.GetValue() == outcome {
						return metric.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return 0
}

// cacheTestClock is a clock whose time can be adjusted by tests.
type cacheTestClock struct {
	clock.Clock
	now time.Time
}

func (c *cacheTestClock) Now() time.Time {
	return c.now
}

// cacheTestComputer is a Computer whose keys are UInt32Values, and
// whose values are UInt32Values as well. The value of each key is
// computed by calling into a function provided by the test. It keeps
// track of the number of times each key is evaluated.
//
// In addition to that, it supports StringValue keys that return the
// value of the key that is requested by the test. Tests should use a
// different StringValue key during every build, so that it is always
// evaluated. This allows tests to observe the value of the requested
// key, regardless of whether it was obtained from the cache.
type cacheTestComputer struct {
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool)
	root      uint32

	lock        sync.Mutex
	evaluations map[uint32]int
	// The number of evaluations of each key that yielded a value.
	completions map[uint32]int
	rootValue   uint32
}

func (*cacheTestComputer) getValue(e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata], key uint32) (uint32, bool) {
	value := e.GetValue(
		model_core.NewSimplePatchedMessage[model_core.ReferenceMetadata](newTestKey(
			cacheTestKeyMessage(key),
		)),
		uint32ValueUnmarshaler,
	)
	if !value.IsSet() {
		return 0, false
	}
	return value.Message.(wellknown.UInt32ValueView).GetValue(), true
}

func (c *cacheTestComputer) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference], e model_evaluation.Environment[object.LocalReference, model_core.ReferenceMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata], error) {
	if _, ok := decodeTestKey(key).(*wrapperspb.StringValue); ok {
		v, ok := c.getValue(e, c.root)
		if !ok {
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
		}
		c.lock.Lock()
		c.rootValue = v
		c.lock.Unlock()
		return protoValue(
			&wrapperspb.UInt32Value{Value: v},
		), nil
	}

	var n uint32
	switch k := decodeTestKey(key).(type) {
	case *wrapperspb.UInt32Value:
		n = k.Value
	case *wrapperspb.Int64Value:
		n = uint32(k.Value)
	case *wrapperspb.UInt64Value:
		n = uint32(k.Value)
	case *wrapperspb.Int32Value:
		n = uint32(k.Value)
	case *wrapperspb.DoubleValue:
		n = uint32(k.Value)
	default:
		panic("unexpected key type")
	}
	c.lock.Lock()
	c.evaluations[n]++
	c.lock.Unlock()

	v, ok := c.functions[n](func(dependency uint32) (uint32, bool) {
		return c.getValue(e, dependency)
	})
	if ok {
		c.lock.Lock()
		if c.completions == nil {
			c.completions = map[uint32]int{}
		}
		c.completions[n]++
		c.lock.Unlock()
	}
	if !ok {
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], model_core.ReferenceMetadata]{}, model_evaluation.ErrMissingDependency
	}
	return protoValue(
		&wrapperspb.UInt32Value{Value: v},
	), nil
}

func (*cacheTestComputer) ComputeObject(keyTypeName string, value model_core.TopLevelMessage[[]byte, object.LocalReference]) (any, error) {
	panic("values do not have objects")
}

// cacheTestHarness can be used to perform successive builds that
// share the same cache.
type cacheTestHarness struct {
	storage                   *cacheTestStorage
	clock                     *cacheTestClock
	graphletReader            model_parser.MessageObjectReader[object.LocalReference, model_evaluation_pb.GraphletView]
	lookupResultReader        model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResultView]
	lookupResultInitialReader model_parser.MessageObjectReader[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView]
	keysReader                model_parser.MessageObjectReader[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]]
	cacheDeterministicEncoder model_encoding.DeterministicBinaryEncoder
	cacheKeyedEncoder         model_encoding.KeyedBinaryEncoder
	builds                    int

	// Queues to use for the next build. If unset, build() creates
	// its own.
	queues model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]

	// The number of hoisted dependencies up to which dependencies
	// are nested into graphlets during the next build.
	maximumHoistedDependenciesCount int

	// The chunking parameters and action tag key reference to use
	// during the next build. The executor derives the action tag
	// key reference from the chunking parameters and the hoisting
	// limit, meaning that builds using different values of these
	// parameters don't share evaluation cache entries.
	chunkingParameters    chunking.Parameters
	actionTagKeyReference object.LocalReference

	// The frontier to use during the next build, if any.
	frontier *model_evaluation.Frontier

	// If set, called by build() after evaluation completes and
	// before results are uploaded.
	inspect func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])
	// If set, whether keys are queued last in, first out.
	depthFirstAdmission *bool

	// If set, the router of units of fan-out.
	fanOutRouter model_evaluation.FanOutRouter

	// If set, the name of the probe key of the next build.
	// Otherwise, every build uses a different one.
	probeName string

	// If set, called by build() after results are uploaded.
	afterUpload func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata])
}

const cacheTestIndirectionMaximumAge = time.Hour

func newCacheTestHarness(t *testing.T) *cacheTestHarness {
	return newCacheTestHarnessWithStorage(t, newCacheTestStorage())
}

// newCacheTestHarnessWithStorage creates a harness that uses existing
// storage, such as a copy of the storage of another harness.
func newCacheTestHarnessWithStorage(t *testing.T, storage *cacheTestStorage) *cacheTestHarness {
	cacheDeterministicEncoder := util.Must(model_encoding.NewEncryptingDeterministicBinaryEncoder(
		bytes.Repeat([]byte{0x42}, 32),
		nil,
	))
	cacheKeyedEncoder := model_encoding.KeyedBinaryEncoder(recordingKeyedEncoder{
		KeyedBinaryEncoder: util.Must(model_encoding.NewEncryptingKeyedBinaryEncoder(
			bytes.Repeat([]byte{0x43}, 32),
			nil,
		)),
		storage: storage,
	})
	return &cacheTestHarness{
		maximumHoistedDependenciesCount: math.MaxInt,
		chunkingParameters:              testChunkingParameters,
		actionTagKeyReference:           object.MustNewSHA256V1LocalReference("9aa6b4ec3b3a1b6c3c4d7b0b07dcb1f3ee5e2e2a59a4b2e5e1f4e0de8d0e5c1a", 100, 0, 0, 0),

		storage: storage,
		clock: &cacheTestClock{
			Clock: clock.SystemClock,
			now:   time.Unix(1700000000, 0),
		},
		graphletReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_pb.GraphletView](),
			),
		),
		lookupResultReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheKeyedEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResultView](),
			),
		),
		lookupResultInitialReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, model_evaluation_cache_pb.LookupResult_InitialView](),
			),
		),
		keysReader: model_parser.NewParsedObjectReader(
			storage,
			model_parser.NewChainedObjectParser(
				model_parser.NewEncodedObjectParser[object.LocalReference](cacheDeterministicEncoder),
				model_parser.NewProtoObjectParser[object.LocalReference, list_pb.ListView[model_evaluation_pb.KeysView]](),
			),
		),
		cacheDeterministicEncoder: cacheDeterministicEncoder,
		cacheKeyedEncoder:         cacheKeyedEncoder,
	}
}

// cacheTestFrontierKeyBase is the lowest key number for which keys
// are encoded as google.protobuf.Int64Value, as opposed to
// google.protobuf.UInt32Value. This permits tests to declare these
// keys as being part of the frontier.
const cacheTestFrontierKeyBase = 1 << 24

var cacheTestFrontier = model_evaluation.NewFrontier([]model_evaluation.FrontierTier{{
	Name:     "test",
	KeyTypes: []string{"google.protobuf.Int64Value"},
}})

// cacheTestDeepFrontierKeyBase is the lowest key number for which
// keys are encoded as google.protobuf.UInt64Value. This permits tests
// to declare these keys as being part of a second tier of the frontier.
const cacheTestDeepFrontierKeyBase = 2 << 24

// cacheTestTopKeyBase is the lowest key number for which keys are
// encoded as google.protobuf.Int32Value. This permits tests to declare
// these keys as being part of a third tier of the frontier.
const cacheTestTopKeyBase = 3 << 24

// cacheTestDeepFrontier is a frontier consisting of three tiers. Keys
// in the "high" tier have deep entries that stop at the "low" tier.
// Keys in the "top" tier have a whole-build entry, and deep entries
// that stop at the "low" tier, and at both lower tiers.
var cacheTestDeepFrontier = model_evaluation.NewFrontier(
	[]model_evaluation.FrontierTier{
		{
			Name:     "low",
			KeyTypes: []string{"google.protobuf.Int64Value"},
		},
		{
			Name:         "high",
			KeyTypes:     []string{"google.protobuf.UInt64Value"},
			DeepStopSets: [][]string{{"low"}},
		},
		{
			Name:         "top",
			KeyTypes:     []string{"google.protobuf.Int32Value"},
			DeepStopSets: [][]string{{}, {"low"}, {"low", "high"}},
		},
	},
)

// cacheTestSourceKeyBase is the lowest key number for which keys are
// encoded as google.protobuf.DoubleValue. This permits tests to
// declare these keys as being part of a fourth tier of the frontier.
const cacheTestSourceKeyBase = 4 << 24

func cacheTestKeyMessage(n uint32) proto.Message {
	if n >= cacheTestSourceKeyBase {
		return &wrapperspb.DoubleValue{Value: float64(n)}
	}
	if n >= cacheTestTopKeyBase {
		return &wrapperspb.Int32Value{Value: int32(n)}
	}
	if n >= cacheTestDeepFrontierKeyBase {
		return &wrapperspb.UInt64Value{Value: uint64(n)}
	}
	if n >= cacheTestFrontierKeyBase {
		return &wrapperspb.Int64Value{Value: int64(n)}
	}
	return &wrapperspb.UInt32Value{Value: n}
}

func cacheTestKey(n uint32) model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference] {
	return util.Must(
		marshalTestTopLevelAny(
			model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
				cacheTestKeyMessage(n),
			),
		),
	)
}

func cacheTestValue(n uint32) model_core.TopLevelMessage[[]byte, object.LocalReference] {
	return model_core.NewSimpleTopLevelMessage[object.LocalReference](
		marshalTestMessage(&wrapperspb.UInt32Value{Value: n}),
	)
}

func cacheTestKeyReference(n uint32) object.LocalReference {
	return util.Must(model_core.ComputeTopLevelMessageReference(cacheTestKey(n), object.SHA256V1ReferenceFormat))
}

// build performs a single build, using the provided values for keys
// for which overrides are present. It returns the value of the root
// key, and the number of times each key was evaluated.
func (h *cacheTestHarness) build(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) (uint32, map[uint32]int) {
	b := h.startBuild(t, functions, overrides, root)
	require.NoError(t, b.evaluate(ctx))
	return b.finish(ctx, t)
}

// cacheTestBuild is a build that is in progress.
type cacheTestBuild struct {
	harness           *cacheTestHarness
	computer          *cacheTestComputer
	queues            model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]
	recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	probeKeyState     *model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]
}

// startBuild creates the RecursiveComputer of a build, without
// evaluating any keys.
func (h *cacheTestHarness) startBuild(
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
) *cacheTestBuild {
	computer := &cacheTestComputer{
		functions:   functions,
		root:        root,
		evaluations: map[uint32]int{},
	}
	recursiveComputer, queues := h.newRecursiveComputer(t, computer, overrides)

	h.builds++
	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: h.getProbeName()},
				),
			),
		),
	)
	require.NoError(t, err)
	return &cacheTestBuild{
		harness:           h,
		computer:          computer,
		queues:            queues,
		recursiveComputer: recursiveComputer,
		probeKeyState:     probeKeyState,
	}
}

// newRecursiveComputer creates a RecursiveComputer that uses the
// harness' storage and settings, and has overrides installed.
func (h *cacheTestHarness) newRecursiveComputer(
	t *testing.T,
	computer model_evaluation.Computer[object.LocalReference, model_core.ReferenceMetadata],
	overrides map[uint32]uint32,
) (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata]) {
	queues := h.queues
	if queues == nil {
		queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	}
	recursiveComputer := model_evaluation.NewRecursiveComputer(
		computer,
		queues,
		object.SHA256V1ReferenceFormat,
		h.chunkingParameters,
		h.storage,
		h.storage,
		h.actionTagKeyReference,
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		h.maximumHoistedDependenciesCount,
	)
	recursiveComputer.SetFrontier(h.frontier)
	if h.depthFirstAdmission != nil {
		recursiveComputer.SetDepthFirstAdmission(*h.depthFirstAdmission)
	}
	if h.fanOutRouter != nil {
		recursiveComputer.SetFanOutRouter(h.fanOutRouter)
	}

	for key, value := range overrides {
		require.NoError(t, recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(value)))
	}
	return recursiveComputer, queues
}

// evaluate evaluates keys until the probe key has been evaluated, or
// evaluation is stalled.
func (b *cacheTestBuild) evaluate(ctx context.Context) error {
	return program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		b.queues.ProcessAllEvaluatableKeys(dependenciesGroup, b.recursiveComputer)
		return b.recursiveComputer.WaitForEvaluation(ctx, b.probeKeyState)
	})
}

// finish uploads the results of a build into the cache. It returns the
// value of the root key, and the number of times each key was
// evaluated.
func (b *cacheTestBuild) finish(ctx context.Context, t *testing.T) (uint32, map[uint32]int) {
	h, recursiveComputer := b.harness, b.recursiveComputer
	if h.inspect != nil {
		h.inspect(recursiveComputer)
	}

	// Upload all results into the cache.
	recursiveComputer.GracefullyStopUploading()
	for {
		shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
		require.NoError(t, err)
		if !shouldContinue {
			break
		}
	}
	if h.afterUpload != nil {
		h.afterUpload(recursiveComputer)
	}
	return b.computer.rootValue, b.computer.evaluations
}

func TestRecursiveComputerCache(t *testing.T) {
	ctx := context.Background()

	// Keys for which overrides are provided.
	const keyA, keyB, keyC = 1, 2, 3
	// Key that is requested.
	const keyRoot = 100

	t.Run("StableDependencies", func(t *testing.T) {
		// The root key always depends on the same set of keys.
		// Results for different values of these keys may be
		// stored in the cache simultaneously.
		h := newCacheTestHarness(t)
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, okA := get(keyA)
				b, okB := get(keyB)
				return a + b, okA && okB
			},
		}

		for _, step := range []struct {
			a, b, value uint32
			expectHit   bool
		}{
			{a: 1, b: 2, value: 3, expectHit: false},
			{a: 1, b: 2, value: 3, expectHit: true},
			{a: 5, b: 2, value: 7, expectHit: false},
			{a: 1, b: 2, value: 3, expectHit: true},
			{a: 5, b: 2, value: 7, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: step.a, keyB: step.b}, keyRoot)
			require.Equal(t, step.value, value)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "a=%d b=%d", step.a, step.b)
			} else {
				require.NotZero(t, evaluations[keyRoot], "a=%d b=%d", step.a, step.b)
			}
		}
	})

	t.Run("GraphletHitIndex", func(t *testing.T) {
		// The initial lookup result contains an index of the
		// graphlet hits that are stored under it. A hit that
		// is contained in the index only requires the initial
		// tag to be resolved. As the index is a bounded set
		// from which the entries having the smallest tag key
		// hashes are dropped, its contents must not depend on
		// the order in which the hits were stored.
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, okA := get(keyA)
				b, okB := get(keyB)
				return a + b, okA && okB
			},
		}
		const statesCount = 12
		indexedStates := func(order []uint32) map[uint32]struct{} {
			h := newCacheTestHarness(t)
			for _, a := range order {
				_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: a, keyB: 2}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
			}
			indexed := map[uint32]struct{}{}
			for a := uint32(0); a < statesCount; a++ {
				before := h.storage.tagResolvesFound
				value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: a, keyB: 2}, keyRoot)
				require.Equal(t, a+2, value)
				require.Zero(t, evaluations[keyRoot])
				switch found := h.storage.tagResolvesFound - before; found {
				case 1:
					// Only the initial tag was resolved.
					indexed[a] = struct{}{}
				case 2:
					// Fell back to resolving the tag
					// of the hit.
				default:
					t.Fatalf("Unexpected number of tags resolved: %d", found)
				}
			}
			return indexed
		}

		var ascending, descending []uint32
		for a := uint32(0); a < statesCount; a++ {
			ascending = append(ascending, a)
			descending = append(descending, statesCount-1-a)
		}
		indexedAscending := indexedStates(ascending)
		require.Len(t, indexedAscending, 8)
		require.Equal(t, indexedAscending, indexedStates(descending))
	})

	// getIndexedGraphletHits returns the references of the objects
	// containing graphlet hits that are stored in indices of
	// initial lookup results, and the keys of the tags under which
	// the same objects are stored. Such objects are identified by
	// being the target of a tag, while also being an outgoing
	// reference of the target of another tag.
	//
	// Apart from the keys that are part of the test, this also
	// includes hits of the keys that build() uses to obtain the
	// value of the root key. As these keys differ between builds,
	// these hits are never looked up.
	getIndexedGraphletHits := func(h *cacheTestHarness) map[object.LocalReference][sha256.Size]byte {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		tagKeysByReference := map[object.LocalReference][sha256.Size]byte{}
		for keyHash, reference := range h.storage.tags {
			tagKeysByReference[reference] = keyHash
		}
		hits := map[object.LocalReference][sha256.Size]byte{}
		for reference := range tagKeysByReference {
			contents := h.storage.objects[reference]
			for i := 0; i < reference.GetDegree(); i++ {
				if childReference := contents.GetOutgoingReference(i); childReference != reference {
					if keyHash, ok := tagKeysByReference[childReference]; ok {
						hits[childReference] = keyHash
					}
				}
			}
		}
		return hits
	}
	countTagResolves := func(h *cacheTestHarness, hits map[object.LocalReference][sha256.Size]byte) int {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		count := 0
		for _, keyHash := range hits {
			count += h.storage.tagResolvesFoundByKey[keyHash]
		}
		return count
	}

	t.Run("GraphletHitIndexObjectMissing", func(t *testing.T) {
		// If the object referenced by the index is absent,
		// the lookup must fall back to resolving the tag.
		h := newCacheTestHarness(t)
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyA)
			},
		}
		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])

		// The hit is served through the index, meaning that
		// the tag of the hit is not resolved.
		hits := getIndexedGraphletHits(h)
		require.NotEmpty(t, hits)
		before := h.storage.tagResolvesFound
		hitTagResolvesBefore := countTagResolves(h, hits)
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.Equal(t, uint32(1), value)
		require.Zero(t, evaluations[keyRoot])
		require.Equal(t, 1, h.storage.tagResolvesFound-before)
		require.Equal(t, hitTagResolvesBefore, countTagResolves(h, hits))

		// Drop the objects containing the graphlet hits, which
		// are referenced both by the index and by the tags of
		// the hits. The lookup must resolve the tag of the
		// hit, which fails to read as well, causing the key to
		// be evaluated again.
		hits = getIndexedGraphletHits(h)
		h.storage.lock.Lock()
		for hitReference := range hits {
			delete(h.storage.objects, hitReference)
		}
		h.storage.lock.Unlock()
		hitTagResolvesBefore = countTagResolves(h, hits)
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.Equal(t, uint32(1), value)
		require.NotZero(t, evaluations[keyRoot])
		require.Equal(t, hitTagResolvesBefore+1, countTagResolves(h, hits))
	})

	t.Run("GraphletHitIndexReadFailure", func(t *testing.T) {
		// If reading the object referenced by the index
		// fails, the lookup must fall back to resolving the
		// tag of the hit. If reading the object through the
		// tag succeeds, the key must not be evaluated.
		h := newCacheTestHarness(t)
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyA)
			},
		}
		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])

		hits := getIndexedGraphletHits(h)
		require.NotEmpty(t, hits)
		h.storage.lock.Lock()
		for hitReference := range hits {
			h.storage.readFailures[hitReference] = 1
		}
		h.storage.lock.Unlock()
		hitTagResolvesBefore := countTagResolves(h, hits)
		missesBefore := getGraphletHitIndexLookups(t, "Miss")
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.Equal(t, uint32(1), value)
		require.Zero(t, evaluations[keyRoot])
		require.Equal(t, hitTagResolvesBefore+1, countTagResolves(h, hits))
		require.Equal(t, missesBefore+1, getGraphletHitIndexLookups(t, "Miss"))

		// Without the read failure, the hit is served through
		// the index again.
		h.storage.lock.Lock()
		clear(h.storage.readFailures)
		h.storage.lock.Unlock()
		hitTagResolvesBefore = countTagResolves(h, hits)
		hitsBefore := getGraphletHitIndexLookups(t, "Hit")
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.Equal(t, uint32(1), value)
		require.Zero(t, evaluations[keyRoot])
		require.Equal(t, hitTagResolvesBefore, countTagResolves(h, hits))
		require.Equal(t, hitsBefore+1, getGraphletHitIndexLookups(t, "Hit"))
	})

	t.Run("GraphletHitIndexConcurrentUpdate", func(t *testing.T) {
		// Storing a hit that only causes an entry to be added
		// to the index of graphlet hits must not overwrite an
		// initial lookup result that another builder stored
		// after it was read, as that would discard changes
		// made by the other builder (e.g., a reduced set of
		// dependencies, or an indirection timestamp).
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyA)
			},
		}
		h := newCacheTestHarness(t)
		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])

		// The other builder stores a hit for another value,
		// starting from an empty cache. This yields an
		// initial lookup result whose index differs.
		hOther := newCacheTestHarness(t)
		_, evaluations = hOther.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])
		var rootTagKeys [][sha256.Size]byte
		for keyHash, reference := range hOther.storage.tags {
			if existingReference, ok := h.storage.tags[keyHash]; ok && existingReference != reference {
				rootTagKeys = append(rootTagKeys, keyHash)
			}
		}
		// Both the root key and the key used to probe its
		// value during the first build have initial lookup
		// results that differ. Only the former is resolved
		// during subsequent builds.
		require.Len(t, rootTagKeys, 2)

		// Let the other builder's results become visible after
		// the initial lookup result is resolved for the
		// second time during the next build. The first time
		// is to perform the lookup, while the second time is
		// to store the hit.
		var resolvesLock sync.Mutex
		resolves := 0
		h.storage.afterResolveTag = func(keyHash [sha256.Size]byte) {
			if slices.Contains(rootTagKeys, keyHash) {
				resolvesLock.Lock()
				resolves++
				copyNow := resolves == 2
				resolvesLock.Unlock()
				if copyNow {
					h.storage.copyFrom(hOther.storage)
				}
			}
		}
		_, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 2}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])
		require.GreaterOrEqual(t, resolves, 2)

		// The initial lookup result stored by the other builder
		// must have been left intact.
		h.storage.lock.Lock()
		for _, keyHash := range rootTagKeys {
			require.Equal(t, hOther.storage.tags[keyHash], h.storage.tags[keyHash])
		}
		h.storage.lock.Unlock()
	})

	t.Run("GraphletHitIndexConcurrentUpdateCachedTag", func(t *testing.T) {
		// Identical to GraphletHitIndexConcurrentUpdate, except
		// that a tag resolver that caches results (F3) still
		// holds the initial lookup result that was read at the
		// start, e.g. because a concurrent lookup put it back
		// into the cache before the other builder stored its
		// own. The tag must be resolved against storage before
		// the index-only update, as the cache would claim that
		// the initial lookup result is unchanged.
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(keyA)
			},
		}
		h := newCacheTestHarness(t)
		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 1}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])

		hOther := newCacheTestHarness(t)
		_, evaluations = hOther.build(ctx, t, functions, map[uint32]uint32{keyA: 3}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])
		var rootTagKeys [][sha256.Size]byte
		for keyHash, reference := range hOther.storage.tags {
			if existingReference, ok := h.storage.tags[keyHash]; ok && existingReference != reference {
				rootTagKeys = append(rootTagKeys, keyHash)
			}
		}
		require.Len(t, rootTagKeys, 2)

		// After the initial lookup result is resolved for the
		// second time, make the other builder's results
		// visible in storage, while the cache continues to
		// hold the values that were read.
		var resolvesLock sync.Mutex
		resolves := 0
		h.storage.afterResolveTag = func(keyHash [sha256.Size]byte) {
			if slices.Contains(rootTagKeys, keyHash) {
				resolvesLock.Lock()
				resolves++
				copyNow := resolves == 2
				resolvesLock.Unlock()
				if copyNow {
					h.storage.lock.Lock()
					cachedTags := map[[sha256.Size]byte]object.LocalReference{}
					for _, rootTagKey := range rootTagKeys {
						cachedTags[rootTagKey] = h.storage.tags[rootTagKey]
					}
					h.storage.cachedTags = cachedTags
					h.storage.lock.Unlock()
					h.storage.copyFrom(hOther.storage)
				}
			}
		}
		_, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 2}, keyRoot)
		require.NotZero(t, evaluations[keyRoot])
		require.GreaterOrEqual(t, resolves, 2)

		h.storage.lock.Lock()
		for _, keyHash := range rootTagKeys {
			require.Equal(t, hOther.storage.tags[keyHash], h.storage.tags[keyHash])
		}
		h.storage.lock.Unlock()
	})

	// graphletHitIndexExposureValue returns the value of keyA that is
	// used by the storage exposure tests for a given variant. The
	// values are large enough for their encodings to be distinctive,
	// so that the tests can assert that they don't occur in storage.
	graphletHitIndexExposureValue := func(variant uint32) uint32 {
		return 0x5ec12e00 + variant
	}
	const graphletHitIndexExposureValueB = 0x0b5c0de5
	graphletHitIndexExposureFunctions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, okA := get(keyA)
			b, okB := get(keyB)
			return a ^ b, okA && okB
		},
	}
	const graphletHitIndexExposureVariants = 12

	// getGraphletHitIndexRoot returns the reference of the object
	// containing the initial lookup result of the root key in the
	// storage exposure tests. It is the only object stored under a
	// tag that references maximumGraphletHitsCount objects that
	// are stored under tags as well. The initial lookup results of
	// the keys that build() uses to probe the value of the root key
	// each have a single variant.
	getGraphletHitIndexRoot := func(t *testing.T, h *cacheTestHarness) object.LocalReference {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		tagTargets := map[object.LocalReference]struct{}{}
		for _, reference := range h.storage.tags {
			tagTargets[reference] = struct{}{}
		}
		var roots []object.LocalReference
		for reference := range tagTargets {
			contents := h.storage.objects[reference]
			indexed := 0
			for i := 0; i < reference.GetDegree(); i++ {
				if _, ok := tagTargets[contents.GetOutgoingReference(i)]; ok {
					indexed++
				}
			}
			if indexed == 8 {
				roots = append(roots, reference)
			}
		}
		require.Len(t, roots, 1)
		return roots[0]
	}

	t.Run("GraphletHitIndexStorageExposure", func(t *testing.T) {
		// Pin what the index of graphlet hits exposes to
		// storage, as accepted by the storage exposure review
		// (test F1-a). The index may link the initial lookup
		// result to at most maximumGraphletHitsCount objects
		// stored under subsequent lookup tags of the same key,
		// through outgoing references. It must not expose tag
		// key hashes, dependencies hashes, keys or values.
		h := newCacheTestHarness(t)
		var dependenciesHashes [][sha256.Size]byte
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			dependenciesHash, ok := model_evaluation.GraphletDependenciesHashForTesting(recursiveComputer, cacheTestKeyReference(keyRoot))
			require.True(t, ok)
			dependenciesHashes = append(dependenciesHashes, dependenciesHash)
		}
		for variant := uint32(0); variant < graphletHitIndexExposureVariants; variant++ {
			_, evaluations := h.build(ctx, t, graphletHitIndexExposureFunctions, map[uint32]uint32{
				keyA: graphletHitIndexExposureValue(variant),
				keyB: graphletHitIndexExposureValueB,
			}, keyRoot)
			require.NotZero(t, evaluations[keyRoot])
		}
		require.Len(t, dependenciesHashes, graphletHitIndexExposureVariants)

		// The only outgoing references of the initial lookup
		// result are those of the index. The dependency lists
		// are small enough to be stored inline. Each of them
		// refers to an object holding a graphlet hit of the
		// root key, which is also stored under a tag of its
		// own. These objects don't link to other tags.
		root := getGraphletHitIndexRoot(t, h)
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		require.Equal(t, 8, root.GetDegree())
		tagTargets := map[object.LocalReference]int{}
		for _, reference := range h.storage.tags {
			tagTargets[reference]++
		}
		require.Equal(t, 1, tagTargets[root])
		rootContents := h.storage.objects[root]
		for i := 0; i < root.GetDegree(); i++ {
			hitReference := rootContents.GetOutgoingReference(i)
			require.Equal(t, 1, tagTargets[hitReference])
			hitContents := h.storage.objects[hitReference]
			for j := 0; j < hitReference.GetDegree(); j++ {
				require.NotContains(t, tagTargets, hitContents.GetOutgoingReference(j))
			}
		}

		// Byte sequences that must not occur in any object
		// in storage: tag key hashes (which would allow
		// computing a tag's decoding parameters when combined
		// with its key data), dependencies hashes (which would
		// permit deriving the decoding parameters of graphlet
		// hits), the hashes of the keys' references (which
		// would allow confirming guessed keys), the encoded
		// values, and the type of the keys.
		forbidden := map[string][]byte{}
		for keyHash := range h.storage.tags {
			forbidden[fmt.Sprintf("tag key hash %x", keyHash)] = keyHash[:]
		}
		for _, dependenciesHash := range dependenciesHashes {
			forbidden[fmt.Sprintf("dependencies hash %x", dependenciesHash)] = dependenciesHash[:]
		}
		for _, key := range []uint32{keyA, keyB, keyRoot} {
			forbidden[fmt.Sprintf("hash of reference of key %d", key)] = cacheTestKeyReference(key).GetHash()
		}
		values := []uint32{graphletHitIndexExposureValueB}
		for variant := uint32(0); variant < graphletHitIndexExposureVariants; variant++ {
			values = append(values, graphletHitIndexExposureValue(variant), graphletHitIndexExposureValue(variant)^graphletHitIndexExposureValueB)
		}
		for _, value := range values {
			forbidden[fmt.Sprintf("varint of value %#x", value)] = binary.AppendUvarint(nil, uint64(value))
			forbidden[fmt.Sprintf("little endian value %#x", value)] = binary.LittleEndian.AppendUint32(nil, value)
		}
		forbidden["key type"] = []byte("google.protobuf.UInt32Value")

		// As a control, the outgoing references of the initial
		// lookup result are stored in plain text, so they must
		// be found by searching the object's data.
		rootData := rootContents.GetFullData()
		for i := 0; i < root.GetDegree(); i++ {
			require.True(t, bytes.Contains(rootData, rootContents.GetOutgoingReference(i).GetHash()))
		}

		for reference, contents := range h.storage.objects {
			data := contents.GetFullData()
			for name, needle := range forbidden {
				require.False(t, bytes.Contains(data, needle), "Object %s contains %s", reference, name)
			}
		}
	})

	t.Run("GraphletHitIndexContentDefined", func(t *testing.T) {
		// The initial lookup result, including its index of
		// graphlet hits, must only depend on the set of hits
		// that were stored. Not on the order in which they
		// were stored, and not on the configuration of the
		// builder (test F1-b). Settings that do affect what is
		// stored, such as the maximum number of hoisted
		// dependencies, are part of the action tag key, and
		// thus cause different tags to be used.
		storeVariants := func(variants []uint32, concurrency uint32) object.LocalReference {
			h := newCacheTestHarness(t)
			h.queues = model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](concurrency).NewQueues()
			for _, variant := range variants {
				_, evaluations := h.build(ctx, t, graphletHitIndexExposureFunctions, map[uint32]uint32{
					keyA: graphletHitIndexExposureValue(variant),
					keyB: graphletHitIndexExposureValueB,
				}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
			}
			return getGraphletHitIndexRoot(t, h)
		}

		var ascending, descending, interleaved []uint32
		for variant := uint32(0); variant < graphletHitIndexExposureVariants; variant++ {
			ascending = append(ascending, variant)
			descending = append(descending, graphletHitIndexExposureVariants-1-variant)
			interleaved = append(interleaved, (variant*5)%graphletHitIndexExposureVariants)
		}
		root := storeVariants(ascending, 1)
		require.Equal(t, root, storeVariants(descending, 8))
		require.Equal(t, root, storeVariants(interleaved, 3))
	})

	t.Run("ManyDependencies", func(t *testing.T) {
		// The root key depends on so many keys that the lists
		// of keys stored in the initial lookup result don't fit
		// inline, causing them to be spilled. Subsequent builds
		// should still be able to obtain cache hits.
		h := newCacheTestHarness(t)
		const firstDependency, dependenciesCount = 1000, 1000
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				sum, ok := uint32(0), true
				for key := uint32(firstDependency); key < firstDependency+dependenciesCount; key++ {
					value, okValue := get(key)
					sum += value
					ok = ok && okValue
				}
				return sum, ok
			},
		}
		overrides := map[uint32]uint32{}
		for key := uint32(firstDependency); key < firstDependency+dependenciesCount; key++ {
			overrides[key] = 1
		}

		for _, expectHit := range []bool{false, true} {
			value, evaluations := h.build(ctx, t, functions, overrides, keyRoot)
			require.Equal(t, uint32(dependenciesCount), value)
			if expectHit {
				require.Zero(t, evaluations[keyRoot])
			} else {
				require.NotZero(t, evaluations[keyRoot])
			}
		}
	})

	// Key whose set of dependencies depends on the value of A.
	varyingFunctions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			if !ok {
				return 0, false
			}
			if a == 0 {
				return get(keyB)
			}
			return get(keyC)
		},
	}

	t.Run("VaryingDependencies", func(t *testing.T) {
		// Cache entries need to be merged, so that keys whose
		// dependencies vary between evaluations can still be
		// obtained from the cache.
		h := newCacheTestHarness(t)
		for i, step := range []struct {
			a, b, c, value uint32
			expectHit      bool
		}{
			// Initial evaluation depends on {A, B}.
			{a: 0, b: 5, c: 7, value: 5, expectHit: false},
			// Evaluation depending on {A, C}. This reduces
			// the initial lookup result to {A}, causing
			// the previous evaluation to be unreachable.
			{a: 1, b: 5, c: 7, value: 7, expectHit: false},
			{a: 0, b: 5, c: 7, value: 5, expectHit: false},
			// Both variants are now present in the cache.
			{a: 1, b: 5, c: 7, value: 7, expectHit: true},
			{a: 0, b: 5, c: 7, value: 5, expectHit: true},
			// Changing the value of B only affects the
			// variant that depends on it.
			{a: 0, b: 6, c: 7, value: 6, expectHit: false},
			{a: 1, b: 6, c: 7, value: 7, expectHit: true},
			{a: 0, b: 6, c: 7, value: 6, expectHit: true},
			{a: 0, b: 5, c: 7, value: 5, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: step.a, keyB: step.b, keyC: step.c}, keyRoot)
			require.Equal(t, step.value, value, "step %d", i)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "step %d", i)
			} else {
				require.NotZero(t, evaluations[keyRoot], "step %d", i)
			}
		}
	})

	t.Run("OutdatedCachedTags", func(t *testing.T) {
		// Tag resolvers may cache results, meaning that the
		// values of tags that are returned may be outdated.
		h := newCacheTestHarness(t)
		build := func(a uint32, expectHit bool, expectedValue uint32) {
			value, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: a, keyB: 5, keyC: 7}, keyRoot)
			require.Equal(t, expectedValue, value)
			if expectHit {
				require.Zero(t, evaluations[keyRoot])
			} else {
				require.NotZero(t, evaluations[keyRoot])
			}
		}
		snapshotTags := func() map[[sha256.Size]byte]object.LocalReference {
			h.storage.lock.Lock()
			defer h.storage.lock.Unlock()
			tags := map[[sha256.Size]byte]object.LocalReference{}
			for keyHash, reference := range h.storage.tags {
				tags[keyHash] = reference
			}
			return tags
		}
		setCachedTags := func(tags map[[sha256.Size]byte]object.LocalReference) {
			h.storage.lock.Lock()
			defer h.storage.lock.Unlock()
			h.storage.cachedTags = map[[sha256.Size]byte]object.LocalReference{}
			for keyHash, reference := range tags {
				h.storage.cachedTags[keyHash] = reference
			}
		}

		// Initial evaluation depends on {A, B}. Remember the
		// tags as they are now.
		build(0, false, 5)
		outdatedTags := snapshotTags()

		// Let a builder without a cache perform an evaluation
		// depending on {A, C}, reducing the initial lookup
		// result to {A}.
		build(1, false, 7)

		// A builder holding the outdated initial lookup result
		// computes a dependencies hash over {A, B}. This still
		// leads to the hit that was stored by the first
		// evaluation, which is valid, as it is keyed by the
		// values of all of its dependencies.
		setCachedTags(outdatedTags)
		build(0, true, 5)

		// For the other variant the outdated initial lookup
		// result leads to a miss. The lookup must be repeated
		// against storage, yielding a hit.
		setCachedTags(outdatedTags)
		build(1, true, 7)

		// Cached tags that refer to objects that are no longer
		// present must be resolved against storage once more.
		h.storage.lock.Lock()
		h.storage.cachedTags = map[[sha256.Size]byte]object.LocalReference{}
		for keyHash := range h.storage.tags {
			h.storage.cachedTags[keyHash] = object.MustNewSHA256V1LocalReference("0000000000000000000000000000000000000000000000000000000000000001", 100, 0, 0, 0)
		}
		h.storage.lock.Unlock()
		build(1, true, 7)
	})

	t.Run("NestedVaryingDependencies", func(t *testing.T) {
		// Variants that only start to differ after multiple
		// lookups. Lookup results returning missing
		// dependencies need to be reduced to the dependencies
		// that are shared by all variants passing through them.
		const keyD = 4
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				a, ok := get(keyA)
				if !ok {
					return 0, false
				}
				if a != 0 {
					return 100, true
				}
				b, ok := get(keyB)
				if !ok {
					return 0, false
				}
				if b == 0 {
					return get(keyC)
				}
				return get(keyD)
			},
		}

		h := newCacheTestHarness(t)
		for i, step := range []struct {
			a, b, value uint32
			expectHit   bool
		}{
			// Depends on {A}.
			{a: 1, b: 0, value: 100, expectHit: false},
			// Depends on {A, B, C}.
			{a: 0, b: 0, value: 30, expectHit: false},
			// Depends on {A, B, D}. The lookup result
			// returning {B, C} is reduced to {B}.
			{a: 0, b: 1, value: 40, expectHit: false},
			// The variant depending on {A, B, C} needs
			// to be re-evaluated, as the lookup result
			// returning {C} is not present yet.
			{a: 0, b: 0, value: 30, expectHit: false},
			// All variants are now present.
			{a: 0, b: 1, value: 40, expectHit: true},
			{a: 0, b: 0, value: 30, expectHit: true},
			{a: 1, b: 0, value: 100, expectHit: true},
		} {
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: step.a, keyB: step.b, keyC: 30, keyD: 40}, keyRoot)
			require.Equal(t, step.value, value, "step %d", i)
			if step.expectHit {
				require.Zero(t, evaluations[keyRoot], "step %d", i)
			} else {
				require.NotZero(t, evaluations[keyRoot], "step %d", i)
			}
		}
	})

	t.Run("IndirectionCollapse", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			elapsed        time.Duration
			expectFinalHit bool
		}{
			// Lookup results containing indirection that
			// were created recently are merged.
			{name: "Recent", elapsed: cacheTestIndirectionMaximumAge / 2, expectFinalHit: true},
			// Lookup results containing indirection that
			// were created a long time ago are overwritten,
			// causing other variants to be discarded.
			{name: "Expired", elapsed: cacheTestIndirectionMaximumAge * 2, expectFinalHit: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newCacheTestHarness(t)
				_, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 0, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.Zero(t, evaluations[keyRoot])

				h.clock.now = h.clock.now.Add(tc.elapsed)
				_, evaluations = h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 0, keyB: 5, keyC: 7}, keyRoot)
				require.NotZero(t, evaluations[keyRoot])

				value, evaluations := h.build(ctx, t, varyingFunctions, map[uint32]uint32{keyA: 1, keyB: 5, keyC: 7}, keyRoot)
				require.Equal(t, uint32(7), value)
				if tc.expectFinalHit {
					require.Zero(t, evaluations[keyRoot])
				} else {
					require.NotZero(t, evaluations[keyRoot])
				}
			})
		}
	})

	t.Run("ValueFallback", func(t *testing.T) {
		// Let the root key depend on a key M and an override
		// Y. M in turn depends on an override X. If M's key
		// reference is lower than the root's, M is stored
		// inside the root's graphlet. This means that the
		// graphlet depends on {X, Y}, while the value depends
		// on {M, Y}.
		const keyX, keyY = 1, 2
		keyM, keyR := uint32(10), uint32(11)
		if bytes.Compare(cacheTestKeyReference(keyM).GetRawReference(), cacheTestKeyReference(keyR).GetRawReference()) > 0 {
			keyM, keyR = keyR, keyM
		}

		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyM: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				x, ok := get(keyX)
				return x / 10, ok
			},
			keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				m, okM := get(keyM)
				y, okY := get(keyY)
				return m + y, okM && okY
			},
		}

		h := newCacheTestHarness(t)
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyX: 1, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.NotZero(t, evaluations[keyM])
		require.NotZero(t, evaluations[keyR])

		// Changing X causes the graphlet lookup to fail.
		// However, M yields the same value as before, meaning
		// that the value of the root can be obtained from the
		// cache.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.NotZero(t, evaluations[keyM])
		require.Zero(t, evaluations[keyR])

		// The previous build should have uploaded the graphlet
		// corresponding to the new value of X, so that M no
		// longer needs to be evaluated.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 4}, keyR)
		require.Equal(t, uint32(4), value)
		require.Zero(t, evaluations[keyM])
		require.Zero(t, evaluations[keyR])

		// Changing Y invalidates both the graphlet and value.
		value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyX: 2, keyY: 5}, keyR)
		require.Equal(t, uint32(5), value)
		require.NotZero(t, evaluations[keyR])
	})
}

// cacheLookupTestQueues places keys whose value is being looked up in
// the cache in a separate queue. The probe keys that are used by
// cacheTestHarness have their own queue, as they are never cached.
// Workers for the queue of the remaining keys are only launched if
// requested, so that tests can assert that cache hits are obtained
// without evaluating any keys.
type cacheLookupTestQueues struct {
	probeQueue       *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	cacheLookupQueue *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	evaluationQueue  *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]
	evaluate         bool
}

func newCacheLookupTestQueues(evaluate bool) *cacheLookupTestQueues {
	return &cacheLookupTestQueues{
		probeQueue:       model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		cacheLookupQueue: model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		evaluationQueue:  model_evaluation.NewRecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata](),
		evaluate:         evaluate,
	}
}

func (q *cacheLookupTestQueues) PickQueue(keyTypeName string, isCacheLookup bool) *model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata] {
	if isCacheLookup {
		return q.cacheLookupQueue
	}
	if keyTypeName == "google.protobuf.StringValue" {
		return q.probeQueue
	}
	return q.evaluationQueue
}

func (q *cacheLookupTestQueues) ProcessAllEvaluatableKeys(group program.Group, computer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
	queues := []*model_evaluation.RecursiveComputerEvaluationQueue[object.LocalReference, model_core.ReferenceMetadata]{q.probeQueue, q.cacheLookupQueue}
	if q.evaluate {
		queues = append(queues, q.evaluationQueue)
	}
	for _, queue := range queues {
		group.Go(func(ctx context.Context, siblingsGroup, group program.Group) error {
			for computer.ProcessNextEvaluatableKey(ctx, queue) {
			}
			return nil
		})
	}
}

func TestRecursiveComputerCacheLookupQueue(t *testing.T) {
	// Cache lookups should be processed by the cache lookup queue,
	// so that they don't occupy the queue that is used to evaluate
	// keys. Only keys for which the lookup yields a miss should be
	// moved to the evaluation queue.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const keyA, keyB, keyRoot = 1, 2, 100
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyB: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a * 2, ok
		},
		keyRoot: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			b, ok := get(keyB)
			return b + 1, ok
		},
	}
	h := newCacheTestHarness(t)

	// Populate the cache.
	h.queues = newCacheLookupTestQueues(true)
	value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: 5}, keyRoot)
	require.Equal(t, uint32(11), value)
	require.NotZero(t, evaluations[keyB])
	require.NotZero(t, evaluations[keyRoot])

	// Rebuilding should yield cache hits for all keys. As nothing
	// needs to be evaluated, the build must complete without any
	// workers for the evaluation queue.
	h.queues = newCacheLookupTestQueues(false)
	value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 5}, keyRoot)
	require.Equal(t, uint32(11), value)
	require.Zero(t, evaluations[keyB])
	require.Zero(t, evaluations[keyRoot])

	// Changing the value of A causes misses, meaning that keys
	// are moved to the evaluation queue.
	h.queues = newCacheLookupTestQueues(true)
	value, evaluations = h.build(ctx, t, functions, map[uint32]uint32{keyA: 6}, keyRoot)
	require.Equal(t, uint32(13), value)
	require.NotZero(t, evaluations[keyB])
	require.NotZero(t, evaluations[keyRoot])
}

func TestRecursiveComputerCacheHoistingOrder(t *testing.T) {
	// Key D depends on key X, which returns either zero or a large
	// value, depending on whether overridden key I is zero.
	// Whether D hoists or nests X depends on how the values of D
	// and X compare.
	ctx := context.Background()
	const keyI, keyX, keyD = 1, 1000, 1001
	const large = 4000000000

	// newBuild returns a function that performs a build using a
	// given function for D. The resulting function returns whether
	// X is hoisted by D, meaning that it is part of the evaluations
	// of D at the top level, as opposed to being nested into the
	// graphlet of D. It also returns the number of times each key
	// was evaluated. Successive builds share the same cache.
	newBuild := func(t *testing.T, functionD func(x uint32) uint32) func(valueX uint32) (bool, map[uint32]int) {
		h := newCacheTestHarness(t)
		return func(valueX uint32) (bool, map[uint32]int) {
			valueI := uint32(0)
			if valueX != 0 {
				valueI = 1
			}
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
				keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					i, ok := get(keyI)
					return i * large, ok
				},
				keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
					x, ok := get(keyX)
					return functionD(x), ok
				},
			}
			isHoisted := false
			h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
				require.NoError(t, err)
				evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
				require.NoError(t, err)
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(keyX).GetRawReference()) {
						isHoisted = true
					}
				}
				evaluations.Discard()
			}
			value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyI: valueI}, keyD)
			require.Equal(t, functionD(valueX), value)
			return isHoisted, evaluations
		}
	}
	negate := func(x uint32) uint32 { return large - x }

	t.Run("SmallerValue", func(t *testing.T) {
		// The value of X is zero, which is smaller than the
		// value of D. X should be hoisted.
		isHoisted, evaluations := newBuild(t, negate)(0)
		require.True(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)
	})

	t.Run("LargerValue", func(t *testing.T) {
		// The value of D is zero, which is smaller than the
		// value of X. X should be nested.
		isHoisted, evaluations := newBuild(t, negate)(large)
		require.False(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)
	})

	t.Run("Alternating", func(t *testing.T) {
		// Even though the keys remain the same, X alternates
		// between being hoisted and nested as the values
		// change.
		build := newBuild(t, negate)
		isHoisted, evaluations := build(0)
		require.True(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 2}, evaluations)

		isHoisted, evaluations = build(large)
		require.False(t, isHoisted)
		require.Equal(t, map[uint32]int{keyX: 1, keyD: 1}, evaluations)

		for i := 0; i < 2; i++ {
			// TODO: D is recomputed, even though it was
			// computed for this value of X before. While X
			// was hoisted, the graphlet of D had the same
			// dependencies as its value, meaning that no
			// separate lookup result for the value was
			// stored. The lookup results for the graphlet
			// were subsequently replaced by ones that
			// depend on I instead of X.
			isHoisted, evaluations = build(0)
			require.True(t, isHoisted)
			require.Equal(t, map[uint32]int{keyD: 1}, evaluations)

			isHoisted, evaluations = build(large)
			require.False(t, isHoisted)
			require.Empty(t, evaluations)
		}
	})
}

func TestRecursiveComputerCacheMaximumHoistedDependenciesCount(t *testing.T) {
	// Key D depends on keys T1 to Tm. Each Tj adds up n keys Fji,
	// each of which returns a large value to which the value of an
	// overridden key is added. As
	// overridden keys are always hoisted, every Tj has n hoisted
	// dependencies, regardless of whether it nests its Fji.
	//
	// Key D always returns zero, while all other keys return
	// non-zero values. This means that D is permitted to nest all
	// of them. The value of each Tj is one byte smaller than that
	// of its predecessor, meaning that they are considered for
	// nesting in order.
	ctx := context.Background()
	rawReference := func(n uint32) []byte {
		return cacheTestKeyReference(n).GetRawReference()
	}
	const keyD = 3000
	const large = 1000000000

	// getHoistedKeys returns which of T1 to Tm are hoisted by D,
	// meaning that they are part of the evaluations of D at the top
	// level, as opposed to being nested into the graphlet of D. It
	// also checks that a subsequent
	// build picks up a change to one of the inputs.
	getHoistedKeys := func(t *testing.T, maximumHoistedDependenciesCount int, m, n uint32) []uint32 {
		keysT := make([]uint32, 0, m)
		for j := uint32(0); j < m; j++ {
			keysT = append(keysT, 1000+j)
		}
		keyF := func(j, i uint32) uint32 { return 2000 + j*n + i }
		keyInput := func(j, i uint32) uint32 { return 1 + j*n + i }

		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: func(get func(uint32) (uint32, bool)) (uint32, bool) {
				allOK := true
				for _, keyT := range keysT {
					_, ok := get(keyT)
					allOK = allOK && ok
				}
				return 0, allOK
			},
		}
		overrides := map[uint32]uint32{}
		for j, keyT := range keysT {
			functions[keyT] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				total, allOK := uint32(0), true
				for i := uint32(0); i < n; i++ {
					v, ok := get(keyF(uint32(j), i))
					total += v
					allOK = allOK && ok
				}
				return total >> (8 * j), allOK
			}
			for i := uint32(0); i < n; i++ {
				functions[keyF(uint32(j), i)] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(keyInput(uint32(j), i))
					return large + v, ok
				}
				overrides[keyInput(uint32(j), i)] = 1
			}
		}

		h := newCacheTestHarness(t)
		h.maximumHoistedDependenciesCount = maximumHoistedDependenciesCount
		var topLevelKeys [][]byte
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, node := range evaluations.Message {
				topLevelKeys = append(topLevelKeys, node.Summary)
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Contains(t, topLevelKeys, rawReference(keyD))

		// Incrementing the first input changes the values of
		// the Fji and Tj depending on it. Only the keys
		// depending on that input should be recomputed. A third
		// build should not recompute anything.
		h.inspect = nil
		overrides[keyInput(0, 0)]++
		value, evaluations := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Equal(t, map[uint32]int{keyF(0, 0): 1, keysT[0]: 1, keyD: 1}, evaluations)
		value, evaluations = h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Empty(t, evaluations)

		var hoistedKeys []uint32
		for j, keyT := range keysT {
			if slices.ContainsFunc(topLevelKeys, func(k []byte) bool {
				return bytes.Equal(k, rawReference(keyT))
			}) {
				hoistedKeys = append(hoistedKeys, uint32(j)+1)
			}
		}
		return hoistedKeys
	}

	t.Run("Fits", func(t *testing.T) {
		// Nesting T1 causes D to have three hoisted
		// dependencies, which is permitted.
		require.Empty(t, getHoistedKeys(t, 3, 1, 3))
	})

	t.Run("Exceeds", func(t *testing.T) {
		// Nesting T1 would cause D to have four hoisted
		// dependencies. T1 is hoisted instead.
		require.Equal(t, []uint32{1}, getHoistedKeys(t, 3, 1, 4))
	})

	t.Run("NoGrowth", func(t *testing.T) {
		// Nesting T1 replaces it by a single hoisted
		// dependency. As that does not cause the number of
		// hoisted dependencies to grow, this is always
		// permitted.
		require.Empty(t, getHoistedKeys(t, 0, 1, 1))
		require.Equal(t, []uint32{1}, getHoistedKeys(t, 0, 1, 2))
	})

	t.Run("Order", func(t *testing.T) {
		// Each of T1 to T3 has two hoisted dependencies. With a
		// maximum of five, T1 and T2 are nested, causing D to
		// have five hoisted dependencies. Nesting T3 as well
		// would cause it to have six.
		require.Equal(t, []uint32{3}, getHoistedKeys(t, 5, 3, 2))
		require.Equal(t, []uint32{2, 3}, getHoistedKeys(t, 4, 3, 2))
		require.Equal(t, []uint32{1, 2, 3}, getHoistedKeys(t, 3, 3, 2))
		require.Empty(t, getHoistedKeys(t, 6, 3, 2))
	})
}

func TestRecursiveComputerCacheSettledDependencies(t *testing.T) {
	// Nesting a dependency may cause dependencies to be hoisted
	// that have a larger value than the one that was nested. This
	// is only acceptable if those can be nested as well.
	ctx := context.Background()
	const keyI, keyJ = 1, 10
	const keyA, keyB, keyZ, keyY, keyX, keyD = 1000, 1100, 1200, 2000, 2001, 2002

	// getHoistedKeys performs a build of D, and returns which of
	// the provided keys are part of the evaluations of D at the
	// top level, as opposed to being nested into the graphlet of
	// D. These are the keys that are hoisted by D, and the ones
	// that are hoisted by those keys.
	var frontier *model_evaluation.Frontier
	getHoistedKeys := func(t *testing.T, maximumHoistedDependenciesCount int, functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), overrides map[uint32]uint32, keys ...uint32) []uint32 {
		h := newCacheTestHarness(t)
		h.maximumHoistedDependenciesCount = maximumHoistedDependenciesCount
		h.frontier = frontier
		hoistedKeys := []uint32{}
		h.inspect = func(recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			ksD, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(keyD))
			require.NoError(t, err)
			evaluations, err := recursiveComputer.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{ksD})
			require.NoError(t, err)
			for _, key := range keys {
				for _, node := range evaluations.Message {
					if bytes.Equal(node.Summary, cacheTestKeyReference(key).GetRawReference()) {
						hoistedKeys = append(hoistedKeys, key)
					}
				}
			}
			evaluations.Discard()
		}
		value, _ := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)

		// A subsequent build should not recompute anything.
		h.inspect = nil
		value, evaluations := h.build(ctx, t, functions, overrides, keyD)
		require.Zero(t, value)
		require.Empty(t, evaluations)
		return hoistedKeys
	}
	constant := func(value uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			allOK := true
			for _, dependency := range dependencies {
				_, ok := get(dependency)
				allOK = allOK && ok
			}
			return value, allOK
		}
	}

	t.Run("OverriddenKey", func(t *testing.T) {
		// D returns zero and depends on X, which returns a
		// larger value. This means that D may nest X. However,
		// X depends on overridden key I, which has a value that
		// is larger still. As overridden keys can never be
		// nested, X cannot be settled and should remain
		// hoisted.
		require.Equal(
			t,
			[]uint32{keyX},
			getHoistedKeys(
				t,
				math.MaxInt,
				map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
					keyD: constant(0, keyX),
					keyX: constant(1000, keyI),
				},
				map[uint32]uint32{keyI: 1000000000},
				keyX,
			),
		)
	})

	t.Run("FrontierKeyNeverNested", func(t *testing.T) {
		// D returns zero and depends on F, which returns a
		// larger value and depends on A. Without a frontier, D
		// nests F, and subsequently A. If F is part of the
		// frontier, D must hoist it. A remains hoisted by F, but
		// is not part of the outcomes of D, as those stop at
		// units of fan-out.
		const keyF = cacheTestFrontierKeyBase + 1
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: constant(0, keyF),
			keyF: constant(1000, keyA),
			keyA: constant(1, keyI),
		}
		overrides := map[uint32]uint32{keyI: 0}
		require.Empty(t, getHoistedKeys(t, math.MaxInt, functions, overrides, keyF, keyA))
		frontier = cacheTestFrontier
		defer func() { frontier = nil }()
		require.Equal(t, []uint32{keyF}, getHoistedKeys(t, math.MaxInt, functions, overrides, keyF, keyA))
	})

	t.Run("FrontierKeyNeverSettledThrough", func(t *testing.T) {
		// D returns zero and depends on X, which depends on F.
		// F returns an even larger value. Without a frontier,
		// X can be settled by replacing F by its settled
		// dependencies, meaning D nests both X and F. If F is
		// part of the frontier, X cannot be settled, so D must
		// hoist X, while X hoists F.
		const keyF = cacheTestFrontierKeyBase + 2
		functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyD: constant(0, keyX),
			keyX: constant(1000, keyF),
			keyF: constant(1000000000, keyI),
		}
		overrides := map[uint32]uint32{keyI: 0}
		require.Empty(t, getHoistedKeys(t, math.MaxInt, functions, overrides, keyX, keyF))
		frontier = cacheTestFrontier
		defer func() { frontier = nil }()
		require.Equal(t, []uint32{keyX, keyF}, getHoistedKeys(t, math.MaxInt, functions, overrides, keyX, keyF))
	})

	// D returns zero and depends on X. X depends on Y and Z1 to Z3.
	// Y depends on A1 and A2, while Z1 to Z3 all depend on B. A1,
	// A2 and B each depend on an overridden key of their own that
	// is zero. The values are ordered as follows:
	//
	//     D < A1 < A2 < B < X < Z1 < Z2 < Z3 < Y
	//
	// X considers Y first. Nesting it would cause X to have five
	// hoisted dependencies (Z1 to Z3, A1 and A2), which exceeds
	// the maximum. Nesting Z1 to Z3 subsequently causes X to only
	// have Y and B as hoisted dependencies. This means that X has
	// a hoisted dependency that has a larger value than X itself.
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyD:     constant(0, keyX),
		keyX:     constant(1000, keyY, keyZ+1, keyZ+2, keyZ+3),
		keyY:     constant(1000000000, keyA+1, keyA+2),
		keyZ + 1: constant(100001, keyB),
		keyZ + 2: constant(100002, keyB),
		keyZ + 3: constant(100003, keyB),
		keyA + 1: constant(1, keyJ+1),
		keyA + 2: constant(2, keyJ+2),
		keyB:     constant(3, keyJ+3),
	}
	overrides := map[uint32]uint32{keyJ + 1: 0, keyJ + 2: 0, keyJ + 3: 0}
	keys := []uint32{keyX, keyY, keyZ + 1, keyZ + 2, keyZ + 3, keyA + 1, keyA + 2, keyB}

	t.Run("Settled", func(t *testing.T) {
		// With a maximum of three hoisted dependencies, X can
		// be settled by replacing Y by A1 and A2. D can
		// therefore nest X, causing Y to be nested as well. As
		// A1, A2 and B can be nested as well, D only ends up
		// depending on the overridden keys.
		require.Empty(t, getHoistedKeys(t, 3, functions, overrides, keys...))
	})

	t.Run("TooManyDependencies", func(t *testing.T) {
		// With a maximum of two hoisted dependencies, X cannot
		// be settled, as that would yield three dependencies.
		// D should hoist X. X in its turn hoists Y and B, and
		// Y hoists A1 and A2.
		require.Equal(
			t,
			[]uint32{keyX, keyY, keyA + 1, keyA + 2, keyB},
			getHoistedKeys(t, 2, functions, overrides, keys...),
		)
	})
}

func TestRecursiveComputerConcurrentUploadAndGetEvaluations(t *testing.T) {
	// Uploading keys having variable dependencies and requesting
	// their evaluations both cause graphlets to be computed, which
	// replaces the value states of the keys and their dependencies.
	// Run these concurrently, so that the race detector can catch
	// any unsynchronized access to value states. As the exact
	// interleaving is not deterministic, this test is not
	// guaranteed to catch all races.
	ctx := context.Background()
	h := newCacheTestHarness(t)

	// Keys 1 to 10 are overridden, making them variable
	// dependencies. Keys 100 to 199 form a chain, where each key
	// also depends on one of the overridden keys. This causes
	// dependencies to be nested into graphlets.
	const overriddenKeys, firstChainKey, chainLength = 10, 100, 100
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < chainLength; i++ {
		key := firstChainKey + i
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(key%overriddenKeys + 1)
			if key > firstChainKey {
				previous, okPrevious := get(key - 1)
				v += previous
				ok = ok && okPrevious
			}
			return v, ok
		}
	}
	lastKey := uint32(firstChainKey + chainLength - 1)
	computer := &cacheTestComputer{
		functions:   functions,
		root:        lastKey,
		evaluations: map[uint32]int{},
	}
	queues := model_evaluation.NewSimpleRecursiveComputerEvaluationQueuesFactory[object.LocalReference, model_core.ReferenceMetadata](4).NewQueues()
	recursiveComputer := model_evaluation.NewRecursiveComputer(
		computer,
		queues,
		object.SHA256V1ReferenceFormat,
		h.chunkingParameters,
		h.storage,
		h.storage,
		h.actionTagKeyReference,
		h.graphletReader,
		h.lookupResultReader,
		h.lookupResultInitialReader,
		h.keysReader,
		h.cacheDeterministicEncoder,
		h.cacheKeyedEncoder,
		h.clock,
		cacheTestIndirectionMaximumAge,
		/* maximumHoistedDependenciesCount = */ math.MaxInt,
	)
	for key := uint32(1); key <= overriddenKeys; key++ {
		require.NoError(t, recursiveComputer.OverrideKeyState(cacheTestKeyReference(key), cacheTestValue(key)))
	}

	probeKeyState, err := recursiveComputer.GetOrCreateKeyState(
		util.Must(
			marshalTestTopLevelAny(
				model_core.NewSimpleTopLevelMessage[object.LocalReference, proto.Message](
					&wrapperspb.StringValue{Value: "probe"},
				),
			),
		),
	)
	require.NoError(t, err)
	require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		queues.ProcessAllEvaluatableKeys(dependenciesGroup, recursiveComputer)
		return recursiveComputer.WaitForEvaluation(ctx, probeKeyState)
	}))

	var chainKeyStates []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]
	for i := uint32(0); i < chainLength; i++ {
		ks, err := recursiveComputer.GetOrCreateKeyState(cacheTestKey(firstChainKey + i))
		require.NoError(t, err)
		chainKeyStates = append(chainKeyStates, ks)
	}

	// Upload all keys, while concurrently requesting evaluations
	// until uploading completes.
	recursiveComputer.GracefullyStopUploading()
	var wg sync.WaitGroup
	var uploadingDone atomic.Bool
	errs := make(chan error, 9)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer uploadingDone.Store(true)
		for {
			shouldContinue, err := recursiveComputer.ProcessNextUploadableKey(ctx)
			if err != nil {
				errs <- err
				return
			}
			if !shouldContinue {
				return
			}
		}
	}()
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := i; !uploadingDone.Load(); j = (j + 8) % len(chainKeyStates) {
				evaluations, err := recursiveComputer.GetEvaluations(ctx, chainKeyStates[j:j+1])
				if err != nil {
					errs <- err
					return
				}
				evaluations.Discard()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	// Requesting evaluations after uploading should still work.
	evaluations, err := recursiveComputer.GetEvaluations(ctx, chainKeyStates)
	require.NoError(t, err)
	require.NotEmpty(t, evaluations.Message)
	evaluations.Discard()
}

func TestRecursiveComputerCacheDeepEntries(t *testing.T) {
	ctx := context.Background()

	// R is part of the "top" tier and depends on override C and on
	// H, which is part of the "high" tier. H depends on X, which is not part of
	// the frontier and depends on L1 and L2, which are part of the
	// "low" tier. L1 and L2 depend on overrides A and B.
	const keyA, keyB, keyC = 1, 2, 3
	const keyX = 101
	const keyR = cacheTestTopKeyBase + 1
	const keyL1, keyL2 = cacheTestFrontierKeyBase + 1, cacheTestFrontierKeyBase + 2
	const keyH = cacheTestDeepFrontierKeyBase + 1
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		keyR: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			c, okC := get(keyC)
			h, okH := get(keyH)
			return c + h, okC && okH
		},
		keyH: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			x, ok := get(keyX)
			return 10 * x, ok
		},
		keyX: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			l1, okL1 := get(keyL1)
			l2, okL2 := get(keyL2)
			return l1 + l2, okL1 && okL2
		},
		keyL1: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			a, ok := get(keyA)
			return a, ok
		},
		keyL2: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			// L2 only depends on whether B is odd.
			b, ok := get(keyB)
			return b % 2, ok
		},
	}
	h := newCacheTestHarness(t)
	h.frontier = cacheTestDeepFrontier

	// build performs a build, returning the value of R, the keys
	// that were evaluated, and the number of tags that were
	// resolved successfully.
	build := func(a, b, c uint32) (uint32, []uint32, int) {
		before := h.storage.tagResolvesFound
		value, evaluations := h.build(ctx, t, functions, map[uint32]uint32{keyA: a, keyB: b, keyC: c}, keyR)
		evaluatedKeys := []uint32{}
		for key := range evaluations {
			evaluatedKeys = append(evaluatedKeys, key)
		}
		slices.Sort(evaluatedKeys)
		return value, evaluatedKeys, h.storage.tagResolvesFound - before
	}

	// The initial build computes everything.
	value, evaluations, _ := build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Equal(t, []uint32{keyX, keyL1, keyL2, keyH, keyR}, evaluations)

	// Building with identical inputs obtains a hit on the
	// whole-build entry, which is keyed by the values of the
	// overridden keys. That is the only tag that is resolved.
	value, evaluations, resolves := build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Empty(t, evaluations)
	require.Equal(t, 1, resolves)

	// Changing B in such a way that the value of L2 remains the
	// same causes the whole-build entry to miss. The deep entry
	// of R that stops at the "low" tier yields a hit, meaning that
	// neither H nor X are evaluated.
	value, evaluations, _ = build(5, 3, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Equal(t, []uint32{keyL2}, evaluations)

	// Changing C causes all deep entries of R to miss, as C is
	// part of every cut. R is recomputed, but H obtains a hit on
	// its own deep entry, meaning that X is not evaluated.
	value, evaluations, _ = build(5, 3, 2000)
	require.Equal(t, uint32(2000+10*(5+1)), value)
	require.Equal(t, []uint32{keyR}, evaluations)

	// Returning to the original inputs yields a hit on the
	// whole-build entry that was written by the first build.
	value, evaluations, resolves = build(5, 1, 1000)
	require.Equal(t, uint32(1000+10*(5+1)), value)
	require.Empty(t, evaluations)
	require.Equal(t, 1, resolves)

	// Changing A changes L1, X and H. Everything above A is
	// recomputed, and results are correct.
	value, evaluations, _ = build(7, 1, 1000)
	require.Equal(t, uint32(1000+10*(7+1)), value)
	require.Equal(t, []uint32{keyX, keyL1, keyH, keyR}, evaluations)
}

// TestRecursiveComputerCacheDeepEntriesStoredTags tests that the tags
// stored by a build do not depend on which deep entries happened to
// yield a hit. For pairs of inputs, it compares the tags written by a
// cold build of the second inputs against a build of the second inputs
// that follows a build of the first inputs, during which some keys
// obtain hits on their deep entries and others don't. No tag of the
// cold build may be missing, and no tag may be written that the cold
// build did not write.
func TestRecursiveComputerCacheDeepEntriesStoredTags(t *testing.T) {
	ctx := context.Background()

	const keyA, keyB, keyC, keyD, keyE, keyF, keyG = 1, 2, 3, 4, 5, 6, 7
	const keyX, keyY = 102, 103
	const keyR = cacheTestTopKeyBase + 1
	const keyL1, keyL2, keyL3, keyL4 = cacheTestFrontierKeyBase + 1, cacheTestFrontierKeyBase + 2, cacheTestFrontierKeyBase + 3, cacheTestFrontierKeyBase + 4
	const keyH1, keyH2, keyH3 = cacheTestDeepFrontierKeyBase + 1, cacheTestDeepFrontierKeyBase + 2, cacheTestDeepFrontierKeyBase + 3
	sum := func(f func(v ...uint32) uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			values := make([]uint32, 0, len(dependencies))
			ok := true
			for _, dependency := range dependencies {
				v, okDependency := get(dependency)
				values = append(values, v)
				ok = ok && okDependency
			}
			return f(values...), ok
		}
	}
	// R, which is part of the "top" tier, depends on Q. Q has a
	// graph containing tiers "low" (L*) and "high" (H*), keys in
	// "low" and "high" depending on keys in the same tier, and keys
	// that are not part of the frontier (X, Y) in between. Q is
	// either part of the "top" tier itself, or not part of the
	// frontier.
	getFunctions := func(keyQ uint32) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
			keyL1: sum(func(v ...uint32) uint32 { return v[0] }, keyA),
			keyL2: sum(func(v ...uint32) uint32 { return v[0] % 2 }, keyB),
			keyL4: sum(func(v ...uint32) uint32 { return v[0] / 2 }, keyD),
			keyL3: sum(func(v ...uint32) uint32 { return v[0] + v[1]%3 }, keyL4, keyC),
			keyX:  sum(func(v ...uint32) uint32 { return v[0] + v[1] }, keyL1, keyL2),
			keyY:  sum(func(v ...uint32) uint32 { return 2 * v[0] }, keyL3),
			keyH1: sum(func(v ...uint32) uint32 { return 10 * v[0] }, keyX),
			keyH2: sum(func(v ...uint32) uint32 { return v[0] + v[1] }, keyH1, keyY),
			keyH3: sum(func(v ...uint32) uint32 { return v[0] + v[1]%2 }, keyY, keyE),
			keyQ:  sum(func(v ...uint32) uint32 { return v[0] + 1000*v[1] + 100000*v[2] }, keyH2, keyH3, keyF),
			keyR:  sum(func(v ...uint32) uint32 { return (v[0] + v[1]) % 7 }, keyQ, keyG),
		}
	}

	type inputs [7]uint32
	overrides := func(in inputs) map[uint32]uint32 {
		m := map[uint32]uint32{}
		for i, v := range in {
			m[uint32(i+1)] = v
		}
		return m
	}
	target := inputs{5, 1, 1, 8, 1, 3, 4}
	priors := map[string]inputs{
		// Every deep entry of the requested key misses, while
		// the keys in the "high" tier hit theirs.
		"OnlyRequestedKeyChanges": {5, 1, 1, 8, 1, 4, 4},
		// The requested key hits its deep entry that stops at
		// the "low" tier.
		"LowTierUnchanged": {5, 3, 1, 8, 1, 3, 4},
		// The requested key hits its deep entry that stops at
		// both tiers, while H1 misses its own.
		"HighTierUnchanged": {6, 0, 1, 8, 1, 3, 4},
		// L3 is unchanged, while C is not.
		"LowChainUnchanged": {5, 1, 4, 8, 1, 3, 4},
		// H3 is unchanged, while E is not.
		"HighKeyUnchanged":      {5, 1, 1, 8, 3, 3, 4},
		"OverrideOfRootChanges": {5, 1, 1, 8, 1, 3, 5},
		"EverythingChanges":     {7, 2, 2, 10, 2, 5, 6},
	}

	for name, keyQ := range map[string]uint32{
		"OneTopKey":     101,
		"NestedTopKeys": cacheTestTopKeyBase + 2,
	} {
		functions := getFunctions(keyQ)
		run := func(prior *inputs) (map[[sha256.Size]byte]struct{}, map[[sha256.Size]byte]struct{}) {
			h := newCacheTestHarness(t)
			h.frontier = cacheTestDeepFrontier
			h.probeName = "probe"
			if prior != nil {
				h.build(ctx, t, functions, overrides(*prior), keyR)
			}
			h.storage.updatedTags = map[[sha256.Size]byte]struct{}{}
			h.build(ctx, t, functions, overrides(target), keyR)
			stored := map[[sha256.Size]byte]struct{}{}
			for keyHash := range h.storage.tags {
				stored[keyHash] = struct{}{}
			}
			return h.storage.updatedTags, stored
		}

		t.Run(name, func(t *testing.T) {
			cold, _ := run(nil)
			coldAgain, _ := run(nil)
			require.Equal(t, cold, coldAgain, "Cold builds store different tags")

			for priorName, prior := range priors {
				t.Run(priorName, func(t *testing.T) {
					written, stored := run(&prior)
					missing, extra := 0, 0
					for keyHash := range cold {
						if _, ok := stored[keyHash]; !ok {
							missing++
						}
					}
					for keyHash := range written {
						if _, ok := cold[keyHash]; !ok {
							extra++
						}
					}
					require.Equal(t, 0, missing, "%d of %d tags of a cold build are missing", missing, len(cold))
					require.Equal(t, 0, extra, "%d tags are written that a cold build does not write", extra)
				})
			}
		})
	}
}

func (h *cacheTestHarness) getProbeName() string {
	if h.probeName != "" {
		return h.probeName
	}
	return fmt.Sprintf("probe-%d", h.builds)
}
