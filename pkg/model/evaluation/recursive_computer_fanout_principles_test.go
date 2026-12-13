package evaluation_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// Tests of the principles of fanout-design-review.md §5: what is
// stored depends on content only, not on scheduling, mode, or which
// entries yielded hits.

// storedLookupResult describes the object that a tag refers to.
type storedLookupResult struct {
	reference object.LocalReference
	// The result of the LookupResult, as returned by WhichResult().
	kind int
}

// isContentResult returns whether a LookupResult is a function of
// content, as opposed to advice (initial entries and entries returning
// missing dependencies), which is merged with what is stored.
func (r storedLookupResult) isContentResult() bool {
	switch r.kind {
	case int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case),
		int(model_evaluation_cache_pb.LookupResult_HitValue_case),
		int(model_evaluation_cache_pb.LookupResult_HitDeep_case),
		int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case):
		return true
	default:
		return false
	}
}

// readLookupResult reads the LookupResult message stored in an object.
func (h *cacheTestHarness) readLookupResult(ctx context.Context, t *testing.T, reference object.LocalReference) (model_core.Message[model_evaluation_cache_pb.LookupResultView, object.LocalReference], bool) {
	parameters, ok := h.storage.getKeyedDecodingParameters(reference)
	if !ok {
		return model_core.Message[model_evaluation_cache_pb.LookupResultView, object.LocalReference]{}, false
	}
	decodable, err := model_core.NewDecodable(reference, parameters)
	require.NoError(t, err)
	lookupResult, err := h.lookupResultReader.ReadObject(ctx, decodable)
	require.NoError(t, err)
	return lookupResult, true
}

// getStoredLookupResults returns, for the provided tags, or every tag
// if nil, the object it refers to and the kind of its LookupResult.
func (h *cacheTestHarness) getStoredLookupResults(ctx context.Context, t *testing.T, tags map[[sha256.Size]byte]struct{}) map[[sha256.Size]byte]storedLookupResult {
	h.storage.lock.Lock()
	references := map[[sha256.Size]byte]object.LocalReference{}
	for keyHash, reference := range h.storage.tags {
		if _, ok := tags[keyHash]; ok || tags == nil {
			references[keyHash] = reference
		}
	}
	h.storage.lock.Unlock()

	results := make(map[[sha256.Size]byte]storedLookupResult, len(references))
	for keyHash, reference := range references {
		lookupResult, ok := h.readLookupResult(ctx, t, reference)
		require.True(t, ok, "Tag refers to an object that is not a LookupResult")
		results[keyHash] = storedLookupResult{
			reference: reference,
			kind:      int(lookupResult.Message.WhichResult()),
		}
	}
	return results
}

// takeUpdatedTags returns the tags that were updated since the last
// call, and resets the set.
func (h *cacheTestHarness) takeUpdatedTags() map[[sha256.Size]byte]struct{} {
	h.storage.lock.Lock()
	defer h.storage.lock.Unlock()
	updatedTags := h.storage.updatedTags
	h.storage.updatedTags = map[[sha256.Size]byte]struct{}{}
	if updatedTags == nil {
		updatedTags = map[[sha256.Size]byte]struct{}{}
	}
	return updatedTags
}

// storedLookupResultDifferences counts the tags that are in only one
// of two sets, and the tags of content results that refer to different
// objects.
type storedLookupResultDifferences struct {
	missing, extra, different int
}

func compareStoredLookupResults(expected, actual map[[sha256.Size]byte]storedLookupResult) storedLookupResultDifferences {
	var d storedLookupResultDifferences
	for keyHash, expectedResult := range expected {
		actualResult, ok := actual[keyHash]
		if !ok {
			d.missing++
		} else if expectedResult.isContentResult() && actualResult != expectedResult {
			d.different++
		}
	}
	for keyHash := range actual {
		if _, ok := expected[keyHash]; !ok {
			d.extra++
		}
	}
	return d
}

func requireIdenticalStoredLookupResults(t *testing.T, expected, actual map[[sha256.Size]byte]storedLookupResult, format string, args ...any) {
	d := compareStoredLookupResults(expected, actual)
	description := fmt.Sprintf(format, args...)
	t.Logf("%s: %d tags, %d missing, %d extra, %d content results different", description, len(expected), d.missing, d.extra, d.different)
	require.Equal(t, storedLookupResultDifferences{}, d, description)
}

// Keys of the graph used by tests of edits. Keys 1 and 2 are
// overridden. L1 and L2 are units of the "low" tier, H and H2 of the
// "high" tier, and R of the "top" tier. M is not a unit. H3 and above
// are optional units of the "high" tier, which do not change when the
// overrides change.
const (
	fanOutEditL1    = cacheTestFrontierKeyBase + 1
	fanOutEditL2    = cacheTestFrontierKeyBase + 2
	fanOutEditM     = 50
	fanOutEditH     = cacheTestDeepFrontierKeyBase + 1
	fanOutEditH2    = cacheTestDeepFrontierKeyBase + 2
	fanOutEditExtra = cacheTestDeepFrontierKeyBase + 3
	fanOutEditR     = cacheTestTopKeyBase + 1
)

// fanOutEditGraph returns a graph in which changing override 2 changes
// L2, H and R, but not L1, M, H2 or the extra units:
//
//	R -> H, H2, extra units
//	H -> M, L2
//	H2, extra units -> M
//	M -> L1
//	L1 -> 1
//	L2 -> 2
func fanOutEditGraph(extraUnits int) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v += vDependency
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		fanOutEditL1: sum(10, 1),
		fanOutEditL2: sum(20, 2),
		fanOutEditM:  sum(1, fanOutEditL1),
		fanOutEditH:  sum(100, fanOutEditM, fanOutEditL2),
		fanOutEditH2: sum(200, fanOutEditM),
	}
	rootDependencies := []uint32{fanOutEditH, fanOutEditH2}
	for i := uint32(0); i < uint32(extraUnits); i++ {
		functions[fanOutEditExtra+i] = sum(300+i, fanOutEditM)
		rootDependencies = append(rootDependencies, fanOutEditExtra+i)
	}
	functions[fanOutEditR] = sum(1000, rootDependencies...)
	return functions
}

// newFanOutPrinciplesHarness creates a harness using the fan-out test
// frontier, and a probe key that is identical across builds, so that
// builds of the same inputs store the same tags.
func newFanOutPrinciplesHarness(t *testing.T, storage *cacheTestStorage) *cacheTestHarness {
	h := newCacheTestHarnessWithStorage(t, storage)
	h.frontier = newFanOutTestFrontier()
	h.probeName = "probe"
	return h
}

// forceRouter returns a router that delegates every unit.
func forceRouter() model_evaluation.FanOutRouter {
	router := model_evaluation.NewEscalatingFanOutRouter(1)
	router.Escalate("test")
	return router
}

// TestFanOutStoredTagsEdit (P3) checks that entries depend on content
// when most lookups yield hits: after a cold build, an edit that changes
// one unit of the "low" tier writes the same tags and content results
// with a single builder and with fan-out. The edit writes exactly the
// content results that a cold build of the new inputs has and one of
// the old inputs does not have, so units that did not change write
// nothing. Besides those, it only updates the initial lookup results
// of recomputed keys, to which F1 adds the new graphlet hits. Every unit that did not change, but is visited, costs two
// resolves (its list of keys in the cut and its deep entry), and no
// writes.
func TestFanOutStoredTagsEdit(t *testing.T) {
	ctx := context.Background()
	before := map[uint32]uint32{1: 1, 2: 2}
	after := map[uint32]uint32{1: 1, 2: 3}

	type editOutcome struct {
		written  map[[sha256.Size]byte]storedLookupResult
		resolves int
		writes   int
	}
	edit := func(t *testing.T, extraUnits int, router model_evaluation.FanOutRouter) editOutcome {
		functions := fanOutEditGraph(extraUnits)
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, functions, before, fanOutEditR)
		h.takeUpdatedTags()
		resolves, writes := h.storage.tagResolves, h.storage.tagUpdates
		if router == nil {
			h.build(ctx, t, functions, after, fanOutEditR)
		} else {
			h.fanOutBuild(ctx, t, functions, after, fanOutEditR, router, 2, 64)
		}
		return editOutcome{
			written:  h.getStoredLookupResults(ctx, t, h.takeUpdatedTags()),
			resolves: h.storage.tagResolves - resolves,
			writes:   h.storage.tagUpdates - writes,
		}
	}
	coldContentResults := func(t *testing.T, overrides map[uint32]uint32) map[[sha256.Size]byte]storedLookupResult {
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, fanOutEditGraph(0), overrides, fanOutEditR)
		results := h.getStoredLookupResults(ctx, t, nil)
		for keyHash, result := range results {
			if !result.isContentResult() {
				delete(results, keyHash)
			}
		}
		return results
	}

	single := edit(t, 0, nil)
	t.Run("Force", func(t *testing.T) {
		requireIdenticalStoredLookupResults(t, single.written, edit(t, 0, forceRouter()).written, "edit, force against single builder")
	})

	t.Run("WritesOnlyWhatChanged", func(t *testing.T) {
		coldBefore, coldAfter := coldContentResults(t, before), coldContentResults(t, after)
		expected := map[[sha256.Size]byte]storedLookupResult{}
		for keyHash, result := range coldAfter {
			if _, ok := coldBefore[keyHash]; !ok {
				expected[keyHash] = result
			}
		}
		// Keys that are recomputed store their new graphlet
		// under the same initial set of dependencies, so F1
		// updates their initial lookup results to add it to
		// the index of graphlet hits. Those are advice, which
		// is merged with what is stored. Every other tag that
		// is written must be a content result that is new.
		writtenContentResults := map[[sha256.Size]byte]storedLookupResult{}
		initialUpdates := 0
		for keyHash, result := range single.written {
			if result.isContentResult() {
				writtenContentResults[keyHash] = result
			} else {
				require.Equal(t, int(model_evaluation_cache_pb.LookupResult_Initial_case), result.kind, "only initial lookup results may be written besides content results")
				initialUpdates++
			}
		}
		t.Logf("edit: %d initial lookup results updated", initialUpdates)
		// Each update of an initial lookup result belongs to a
		// key that was recomputed, which stores a new graphlet.
		newGraphlets := 0
		for _, result := range expected {
			if result.kind == int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case) {
				newGraphlets++
			}
		}
		require.LessOrEqual(t, initialUpdates, newGraphlets)
		requireIdenticalStoredLookupResults(t, expected, writtenContentResults, "edit against content results new to a cold build")
		require.Equal(t, len(expected)+initialUpdates, single.writes)
	})

	t.Run("VisitedUnitsCostTwoResolves", func(t *testing.T) {
		const extraUnits = 4
		withExtraUnits := edit(t, extraUnits, nil)
		t.Logf("edit: %d resolves and %d writes; with %d more unchanged units: %d resolves and %d writes", single.resolves, single.writes, extraUnits, withExtraUnits.resolves, withExtraUnits.writes)
		require.Equal(t, 2*extraUnits, withExtraUnits.resolves-single.resolves)
		require.Equal(t, single.writes, withExtraUnits.writes)
	})
}

// TestFanOutStoredTagsModes (P2) checks that a single builder, collapsed
// mode and force store the same tags and content results.
func TestFanOutStoredTagsModes(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()

	hSingle := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	hSingle.build(ctx, t, functions, overrides, root)
	expected := hSingle.getStoredLookupResults(ctx, t, nil)

	for _, mode := range []struct {
		name   string
		router func() model_evaluation.FanOutRouter
	}{
		{"Collapsed", func() model_evaluation.FanOutRouter { return model_evaluation.NewEscalatingFanOutRouter(2) }},
		{"Force", forceRouter},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
			h.fanOutBuild(ctx, t, functions, overrides, root, mode.router(), 2, 64)
			requireIdenticalStoredLookupResults(t, expected, h.getStoredLookupResults(ctx, t, nil), "%s against single builder", mode.name)
		})
	}
}

// TestFanOutStoredTagsNoWholeInputEntries (P4) checks that the only
// entries keyed by the values of all overridden keys are the
// whole-build entries of keys of the "top" tier (D1). Deep entries for
// the empty stop set are the only ones without a list of keys in the
// cut.
func TestFanOutStoredTagsNoWholeInputEntries(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()
	h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	h.build(ctx, t, functions, overrides, root)

	deepEntries, wholeBuildEntries := 0, 0
	for _, result := range h.getStoredLookupResults(ctx, t, nil) {
		if result.kind != int(model_evaluation_cache_pb.LookupResult_HitDeep_case) {
			continue
		}
		deepEntries++
		lookupResult, ok := h.readLookupResult(ctx, t, result.reference)
		require.True(t, ok)
		if !lookupResult.Message.GetHitDeep().GetCutKeysLookupResultReference().IsSet() {
			wholeBuildEntries++
		}
	}
	t.Logf("%d deep entries, of which %d for the empty stop set", deepEntries, wholeBuildEntries)
	// The root is the only key of the "top" tier.
	require.Equal(t, 1, wholeBuildEntries)
}

// TestFanOutStoredTagsRequestedKeys (P5) checks that a unit requested
// directly by a task stores the same tags and content results as a unit
// that a build reaches as a dependency (D3).
func TestFanOutStoredTagsRequestedKeys(t *testing.T) {
	ctx := context.Background()
	functions := fanOutEditGraph(0)
	overrides := map[uint32]uint32{1: 1, 2: 2}

	hDependency := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	hDependency.build(ctx, t, functions, overrides, fanOutEditR)
	expected := hDependency.getStoredLookupResults(ctx, t, nil)

	// Request H directly, through the path of the executor for
	// tasks. Units it depends on are evaluated by the same task.
	h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	runner := &model_evaluation.InProcessFanOutBatchRunner[object.LocalReference, model_core.ReferenceMetadata]{
		NewRecursiveComputer: func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], error) {
			rc, queues := h.newRecursiveComputer(t, &cacheTestComputer{functions: functions, evaluations: map[uint32]int{}}, overrides)
			return rc, queues, nil
		},
		UploadConcurrency: 2,
	}
	localKeys := map[object.LocalReference]model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{}
	for _, key := range []uint32{fanOutEditL1, fanOutEditL2} {
		localKeys[cacheTestKeyReference(key)] = cacheTestKey(key)
	}
	result, err := runner.RunBatch(ctx, model_evaluation.FanOutBatch[object.LocalReference]{
		Keys:      []model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, object.LocalReference]{cacheTestKey(fanOutEditH)},
		LocalKeys: localKeys,
	})
	require.NoError(t, err)
	require.Empty(t, result.NeededKeys)
	require.NoError(t, result.Failure)

	actual := h.getStoredLookupResults(ctx, t, nil)
	require.NotEmpty(t, actual)
	for keyHash, actualResult := range actual {
		expectedResult, ok := expected[keyHash]
		require.True(t, ok, "Requesting a unit stores a tag that reaching it as a dependency does not")
		if expectedResult.isContentResult() {
			require.Equal(t, expectedResult, actualResult)
		}
	}
	t.Logf("unit requested directly: %d tags, all stored identically when reached as a dependency", len(actual))
}

// TestDeepEntryHeight (P8) checks that the height of stored objects is
// bounded on graphs with long chains of units of one tier, and does not
// depend on the mode. The graph is a chain of N units of the "high"
// tier, each depending on the previous one through a key that is not a
// unit.
func TestDeepEntryHeight(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{10, 150, 300, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			const firstUnit, firstPrivate = cacheTestDeepFrontierKeyBase + 1, 1000
			root := uint32(cacheTestTopKeyBase + 1)
			functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
			for i := uint32(0); i < uint32(n); i++ {
				previous := uint32(1)
				if i > 0 {
					previous = firstUnit + i - 1
				}
				functions[firstPrivate+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(previous)
					return (v*7 + i) % 1000003, ok
				}
				functions[firstUnit+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
					v, ok := get(firstPrivate + i)
					return (v + 1) % 1000003, ok
				}
			}
			functions[root] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(firstUnit + uint32(n) - 1)
			}
			overrides := map[uint32]uint32{1: 1}

			maximumObjectHeight := func(h *cacheTestHarness) int {
				h.storage.lock.Lock()
				defer h.storage.lock.Unlock()
				height := 0
				for reference := range h.storage.objects {
					height = max(height, reference.GetHeight())
				}
				return height
			}

			hSingle := newFanOutPrinciplesHarness(t, newCacheTestStorage())
			var single fanOutBuildOutcome
			hSingle.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				single.addStatistics(rc.GetStatistics())
			}
			hSingle.build(ctx, t, functions, overrides, root)
			hSingle.afterUpload = nil

			hForce := newFanOutPrinciplesHarness(t, newCacheTestStorage())
			force := hForce.fanOutBuild(ctx, t, functions, overrides, root, forceRouter(), 2, 64)

			t.Logf(
				"chain of %d units: largest object height %d single, %d force; largest deep entry %d single, %d force; uncovered references %d single, %d force",
				n,
				maximumObjectHeight(hSingle),
				maximumObjectHeight(hForce),
				single.maximumDeepEntryHeight,
				force.maximumDeepEntryHeight,
				single.uncoveredDeepEntryReferences,
				force.uncoveredDeepEntryReferences,
			)
			require.LessOrEqual(t, maximumObjectHeight(hSingle), 199)
			require.LessOrEqual(t, maximumObjectHeight(hForce), 199)
			require.Equal(t, maximumObjectHeight(hSingle), maximumObjectHeight(hForce))
			require.Equal(t, single.uncoveredDeepEntryReferences, force.uncoveredDeepEntryReferences)
			if n <= 150 {
				require.Zero(t, single.uncoveredDeepEntryReferences)
			} else {
				require.NotZero(t, single.uncoveredDeepEntryReferences)
			}
			requireIdenticalStoredLookupResults(t, hSingle.getStoredLookupResults(ctx, t, nil), hForce.getStoredLookupResults(ctx, t, nil), "chain of %d units, force against single builder", n)
		})
	}
}

// TestDeepEntryCoverage (P9) checks what deep entries keep alive. After
// a no-op build, which only resolves the whole-build entry of R, every
// object that cannot be reached from a tag that the build resolved or
// wrote is removed, as an expiring lease would. An edit then changes L2,
// H and R. Their deep entries all miss, so they are recomputed, as is M,
// which lies between H and L1. L1 and H2, whose deep entries hit, are
// not recomputed, even though the no-op build skipped them.
//
// As a negative control, the same is done without deep entries
// referring to the deep entries of units below them. L1 and H2 are then
// recomputed as well.
func TestDeepEntryCoverage(t *testing.T) {
	ctx := context.Background()
	functions := fanOutEditGraph(0)
	run := func(t *testing.T) map[uint32]struct{} {
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 2}, fanOutEditR)
		h.storage.collectGarbage()

		_, evaluations := h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 2}, fanOutEditR)
		require.Empty(t, evaluations)
		require.NotZero(t, h.storage.collectGarbage())

		_, evaluations = h.build(ctx, t, functions, map[uint32]uint32{1: 1, 2: 3}, fanOutEditR)
		recomputed := map[uint32]struct{}{}
		for key := range evaluations {
			recomputed[key] = struct{}{}
		}
		return recomputed
	}

	t.Run("Covered", func(t *testing.T) {
		evaluations := run(t)
		t.Logf("recomputed after expiry: %v", evaluations)
		require.Equal(t, map[uint32]struct{}{
			fanOutEditL2: {},
			fanOutEditH:  {},
			fanOutEditM:  {},
			fanOutEditR:  {},
		}, evaluations)
	})

	t.Run("NegativeControl", func(t *testing.T) {
		previous := model_evaluation.SetCoverDeepEntriesOfUnitsForTesting(false)
		defer model_evaluation.SetCoverDeepEntriesOfUnitsForTesting(previous)
		evaluations := run(t)
		t.Logf("recomputed after expiry, without coverage: %v", evaluations)
		require.Contains(t, evaluations, uint32(fanOutEditL1))
		require.Contains(t, evaluations, uint32(fanOutEditH2))
	})
}

// TestDeepEntryHeaderShape (P13) checks that the outgoing references of
// every stored deep entry are limited to what D6 permits: its graphlet
// entry, its list of keys in the cut, deep entries (its next finer one,
// and those of units below it), and the B-tree nodes holding the
// latter. In particular, deep entries never refer to initial entries,
// entries returning missing dependencies, or the graphlet entries of
// other keys.
func TestDeepEntryHeaderShape(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()
	h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
	h.build(ctx, t, functions, overrides, root)

	getOutgoingReferences := func(reference object.LocalReference) []object.LocalReference {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		contents, ok := h.storage.objects[reference]
		require.True(t, ok)
		references := make([]object.LocalReference, 0, reference.GetDegree())
		for i := 0; i < reference.GetDegree(); i++ {
			references = append(references, contents.GetOutgoingReference(i))
		}
		return references
	}

	deepEntries, coveredEntries := 0, 0
	for _, result := range h.getStoredLookupResults(ctx, t, nil) {
		if result.kind != int(model_evaluation_cache_pb.LookupResult_HitDeep_case) {
			continue
		}
		deepEntries++
		counts := map[int]int{}
		pending := getOutgoingReferences(result.reference)
		for len(pending) > 0 {
			reference := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			lookupResult, ok := h.readLookupResult(ctx, t, reference)
			if !ok {
				// A node of the B-tree of covered deep
				// entries. Only covered entries and further
				// nodes may be reached through it.
				pending = append(pending, getOutgoingReferences(reference)...)
				continue
			}
			counts[int(lookupResult.Message.WhichResult())]++
		}
		require.Equal(t, 1, counts[int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case)], "A deep entry must refer to exactly one graphlet entry")
		require.LessOrEqual(t, counts[int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case)], 1, "A deep entry may only refer to its own list of keys in the cut")
		delete(counts, int(model_evaluation_cache_pb.LookupResult_HitGraphlet_case))
		delete(counts, int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case))
		coveredEntries += counts[int(model_evaluation_cache_pb.LookupResult_HitDeep_case)]
		delete(counts, int(model_evaluation_cache_pb.LookupResult_HitDeep_case))
		require.Empty(t, counts, "A deep entry refers to advice or values")
	}
	t.Logf("%d deep entries, referring to %d deep entries in total", deepEntries, coveredEntries)
	require.NotZero(t, coveredEntries)
}

// TestFanOutDelegatedLookup (P10) checks that delegated units are found
// without relying on any particular entry existing (D1, D5). In each
// case, a build by a single builder and a build with every unit
// delegated start from copies of the same storage, and must write the
// same tags and content results.
func TestFanOutDelegatedLookup(t *testing.T) {
	ctx := context.Background()
	before := map[uint32]uint32{1: 1, 2: 2}

	// compare performs the first build, and the second build with a
	// single builder and with fan-out. It returns the coordinator's
	// statistics of the latter.
	compare := func(t *testing.T, functionsBefore, functionsAfter map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), after map[uint32]uint32, prepare func(h *cacheTestHarness)) model_evaluation.FanOutCoordinatorStatistics {
		hBefore := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		if functionsBefore != nil {
			hBefore.build(ctx, t, functionsBefore, before, fanOutEditR)
		}
		if prepare != nil {
			prepare(hBefore)
		}

		hSingle := newFanOutPrinciplesHarness(t, hBefore.storage.clone())
		valueSingle, _ := hSingle.build(ctx, t, functionsAfter, after, fanOutEditR)
		hForce := newFanOutPrinciplesHarness(t, hBefore.storage.clone())
		outcome := hForce.fanOutBuild(ctx, t, functionsAfter, after, fanOutEditR, forceRouter(), 2, 64)
		require.Equal(t, valueSingle, outcome.value)
		requireIdenticalStoredLookupResults(
			t,
			hSingle.getStoredLookupResults(ctx, t, hSingle.takeUpdatedTags()),
			hForce.getStoredLookupResults(ctx, t, hForce.takeUpdatedTags()),
			"force against single builder",
		)
		return outcome.statistics
	}

	t.Run("StaleCutKeys", func(t *testing.T) {
		// H depends on L2 only while override 1 is odd. After
		// override 1 changes, the list of keys in the cut of H
		// still names L2, which a delegated lookup of H
		// evaluates before missing.
		functions := fanOutEditGraph(0)
		functions[fanOutEditH] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v1, ok1 := get(1)
			vM, okM := get(fanOutEditM)
			v := 100 + vM
			if v1%2 == 1 {
				vL2, okL2 := get(fanOutEditL2)
				v += vL2
				okM = okM && okL2
			}
			return v, ok1 && okM
		}
		compare(t, functions, functions, map[uint32]uint32{1: 2, 2: 2}, nil)
	})

	t.Run("WithoutVariableDependencies", func(t *testing.T) {
		// C is a unit whose value is constant. It has no deep
		// entries, but its value is stored in its initial
		// entry, which a delegated lookup uses.
		const keyC = cacheTestDeepFrontierKeyBase + 50
		functions := fanOutEditGraph(0)
		functions[keyC] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			return 7, true
		}
		root := functions[fanOutEditR]
		functions[fanOutEditR] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := root(get)
			vC, okC := get(keyC)
			return v + vC, ok && okC
		}
		compare(t, nil, functions, before, nil)
		compare(t, functions, functions, map[uint32]uint32{1: 1, 2: 3}, nil)
	})

	t.Run("CutKeysUnavailable", func(t *testing.T) {
		// The objects containing the lists of keys in cuts have
		// been removed, as if their leases expired, so that no
		// deep entry can be looked up. Delegated units then
		// wait, and are evaluated by tasks.
		functions := fanOutEditGraph(0)
		compare(t, functions, functions, map[uint32]uint32{1: 1, 2: 3}, func(h *cacheTestHarness) {
			removed := 0
			for _, result := range h.getStoredLookupResults(ctx, t, nil) {
				if result.kind == int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case) {
					h.storage.lock.Lock()
					delete(h.storage.objects, result.reference)
					h.storage.lock.Unlock()
					removed++
				}
			}
			require.NotZero(t, removed)
		})
	})

	t.Run("SourceUnit", func(t *testing.T) {
		// S is a unit of the "source" tier, which has no deep
		// entries. It is not delegated, so the coordinator
		// creates tasks only for the five other units.
		const keyS = cacheTestSourceKeyBase + 1
		functions := fanOutEditGraph(0)
		functions[keyS] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(1)
			return v + 5, ok
		}
		functions[fanOutEditL1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(keyS)
			return v + 10, ok
		}
		statistics := compare(t, nil, functions, before, nil)
		require.Equal(t, uint64(5), statistics.Tasks)
	})
}

// TestDeepCutListsWithTagCache checks that lists of keys in cuts that
// a tag cache serves after they were replaced in storage do not cause
// units to be recomputed, or their deep entries to be written again.
//
// H depends on L2 only while override 3 is odd, so its cut changes
// when override 3 changes, while L1, M, H2 and the extra units do not.
// Override 4 only feeds R, so that changing it causes R's entries to
// miss, and R to visit every unit below it.
func TestDeepCutListsWithTagCache(t *testing.T) {
	ctx := context.Background()
	newFunctions := func(extraUnits int) map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
		functions := fanOutEditGraph(extraUnits)
		functions[fanOutEditH] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v3, ok3 := get(3)
			vM, okM := get(fanOutEditM)
			v := 100 + vM
			if v3%2 == 1 {
				vL2, okL2 := get(fanOutEditL2)
				v += vL2
				okM = okM && okL2
			}
			return v, ok3 && okM
		}
		root := functions[fanOutEditR]
		functions[fanOutEditR] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := root(get)
			v4, ok4 := get(4)
			return v + v4, ok && ok4
		}
		return functions
	}
	stateX := map[uint32]uint32{1: 1, 2: 2, 3: 1, 4: 1}
	stateY := map[uint32]uint32{1: 1, 2: 2, 3: 2, 4: 1}
	stateZ := map[uint32]uint32{1: 1, 2: 2, 3: 2, 4: 2}
	snapshotTags := func(h *cacheTestHarness) map[[sha256.Size]byte]object.LocalReference {
		h.storage.lock.Lock()
		defer h.storage.lock.Unlock()
		tags := make(map[[sha256.Size]byte]object.LocalReference, len(h.storage.tags))
		for keyHash, reference := range h.storage.tags {
			tags[keyHash] = reference
		}
		return tags
	}

	type outcome struct {
		evaluations map[uint32]int
		written     map[[sha256.Size]byte]storedLookupResult
		resolves    int
	}

	// run builds X and Y, so that the list of keys in the cut of H
	// in storage differs from the one of X. It then builds Z, which
	// changes R but not H, optionally with a tag cache that still
	// holds every tag as it was after building X.
	run := func(t *testing.T, extraUnits int, staleCache bool) outcome {
		functions := newFunctions(extraUnits)
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, functions, stateX, fanOutEditR)
		tagsAfterX := snapshotTags(h)
		h.build(ctx, t, functions, stateY, fanOutEditR)
		if staleCache {
			h.storage.cachedTags = tagsAfterX
		}
		h.takeUpdatedTags()
		resolves := h.storage.tagResolves
		_, evaluations := h.build(ctx, t, functions, stateZ, fanOutEditR)
		return outcome{
			evaluations: evaluations,
			written:     h.getStoredLookupResults(ctx, t, h.takeUpdatedTags()),
			resolves:    h.storage.tagResolves - resolves,
		}
	}

	t.Run("StaleListsAreReadAgain", func(t *testing.T) {
		const extraUnits = 4
		withoutCache := run(t, extraUnits, false)
		withCache := run(t, extraUnits, true)
		t.Logf("without cache: %d resolves, %d tags written; with stale cache: %d resolves, %d tags written", withoutCache.resolves, len(withoutCache.written), withCache.resolves, len(withCache.written))

		// Only R is recomputed. H obtains a hit on its deep
		// entry, after reading its list of keys in the cut
		// from storage.
		require.Equal(t, []uint32{fanOutEditR}, slices.Collect(maps.Keys(withoutCache.evaluations)))
		require.Equal(t, []uint32{fanOutEditR}, slices.Collect(maps.Keys(withCache.evaluations)))
		requireIdenticalStoredLookupResults(t, withoutCache.written, withCache.written, "tags written with a stale cache against without")

		// Units that did not change cost two resolves each,
		// with or without the cache.
		fewerUnits := run(t, 0, true)
		require.Equal(t, 2*extraUnits, withCache.resolves-fewerUnits.resolves)
		require.Equal(t, len(fewerUnits.written), len(withCache.written))
	})

	t.Run("ReplacedListsLeaveCache", func(t *testing.T) {
		// The cache holds every tag as it was after building
		// X while Y is built. Building Y replaces the list of
		// keys in the cut of H, which must remove the outdated
		// list from the cache.
		functions := newFunctions(0)
		h := newFanOutPrinciplesHarness(t, newCacheTestStorage())
		h.build(ctx, t, functions, stateX, fanOutEditR)
		h.storage.cachedTags = snapshotTags(h)
		h.takeUpdatedTags()
		h.build(ctx, t, functions, stateY, fanOutEditR)
		written := h.getStoredLookupResults(ctx, t, h.takeUpdatedTags())
		cutListsWritten := 0
		h.storage.lock.Lock()
		for keyHash, result := range written {
			if result.kind == int(model_evaluation_cache_pb.LookupResult_DeepCutKeys_case) {
				cutListsWritten++
			}
			if cached, ok := h.storage.cachedTags[keyHash]; ok {
				require.Equal(t, h.storage.tags[keyHash], cached, "The cache retains a value of a tag that was replaced")
			}
		}
		h.storage.lock.Unlock()
		require.NotZero(t, cutListsWritten)
	})
}
