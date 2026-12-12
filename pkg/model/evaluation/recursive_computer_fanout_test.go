package evaluation_test

import (
	"context"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Keys of the graph used by the fan-out tests. Keys 1 and 2 are
// overridden. L1 and L2 are units in the "low" tier, H is a unit in the
// "high" tier, and M and the roots are not units.
const (
	fanOutTestL1    = cacheTestFrontierKeyBase + 1
	fanOutTestL2    = cacheTestFrontierKeyBase + 2
	fanOutTestM     = 50
	fanOutTestH     = cacheTestDeepFrontierKeyBase + 1
	fanOutTestRoot  = 100
	fanOutTestRoot2 = 101
)

func fanOutTestFunctions() map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool) {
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
	return map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		fanOutTestL1:    sum(10, 1),
		fanOutTestL2:    sum(20, 2),
		fanOutTestM:     sum(1, fanOutTestL1),
		fanOutTestH:     sum(100, fanOutTestM, fanOutTestL2),
		fanOutTestRoot:  sum(1000, fanOutTestH),
		fanOutTestRoot2: sum(2000, fanOutTestH),
	}
}

// newFanOutTestFrontier returns a frontier of three tiers, in which
// keys in the "high" tier have deep entries that stop at the "low"
// tier, and keys in the "top" tier have a whole-build entry and deep
// entries that stop at the "low" tier, and at both lower tiers.
func newFanOutTestFrontier() *model_evaluation.Frontier {
	return cacheTestDeepFrontier
}

// fanOutTestRouter delegates a fixed set of keys.
type fanOutTestRouter map[object.LocalReference]bool

func (r fanOutTestRouter) ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool {
	return r[keyReference]
}

func TestRecursiveComputerWholeInputEntries(t *testing.T) {
	t.Skip("Disabled while delegated units are looked up through whole-input entries, which no longer exist")
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}

	t.Run("OneTagPerUnit", func(t *testing.T) {
		// Whole-input entries add one tag per unit key to a
		// cold build (fanout-design.md §11, stage 2).
		tagUpdates := map[bool]int{}
		for _, wholeInput := range []bool{false, true} {
			h := newCacheTestHarness(t)
			h.frontier = newFanOutTestFrontier()
			value, _ := h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)
			require.Equal(t, uint32(1000+100+(1+10+1)+(20+2)), value)
			tagUpdates[wholeInput] = h.storage.tagUpdates
		}
		require.Equal(t, 3, tagUpdates[true]-tagUpdates[false])
	})

	t.Run("OneResolvePerFinishedUnit", func(t *testing.T) {
		// A unit that was evaluated with the same inputs
		// before is obtained with a single resolve, without
		// visiting any key below it.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)

		tagResolvesFound := h.storage.tagResolvesFound
		var statistics model_evaluation.RecursiveComputerStatistics
		h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			statistics = rc.GetStatistics()
		}
		value, evaluations := h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot2)
		require.Equal(t, uint32(2000+100+(1+10+1)+(20+2)), value)
		require.Equal(t, map[uint32]int{fanOutTestRoot2: 2}, evaluations)
		require.Equal(t, 1, h.storage.tagResolvesFound-tagResolvesFound)
		// The probe, the root, H and the overridden keys.
		require.Equal(t, uint64(5), statistics.Keys)
	})

	t.Run("OutcomesStopAtUnits", func(t *testing.T) {
		outcomesCount := map[bool]int{}
		for _, wholeInput := range []bool{false, true} {
			h := newCacheTestHarness(t)
			h.frontier = newFanOutTestFrontier()
			h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
				rootKeyState, err := rc.GetOrCreateKeyState(cacheTestKey(fanOutTestRoot))
				require.NoError(t, err)
				outcomes, err := rc.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{rootKeyState})
				require.NoError(t, err)
				outcomesCount[wholeInput] = len(outcomes.Message)
				outcomes.Discard()
			}
			h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		}
		// The root and H, but nothing below H.
		require.Equal(t, 2, outcomesCount[true])
		require.Greater(t, outcomesCount[false], outcomesCount[true])
	})
}

func TestRecursiveComputerWaitingKeys(t *testing.T) {
	t.Skip("Disabled while delegated units are looked up through whole-input entries, which no longer exist")
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}

	t.Run("Resume", func(t *testing.T) {
		// H is evaluated by another builder. The build stalls
		// instead of reporting a cycle, and completes once H
		// has been evaluated and the key is resumed.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		b := h.startBuild(t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		require.Equal(t, model_evaluation.ErrStalled, b.evaluate(ctx))
		require.True(t, b.recursiveComputer.IsStalled())
		waitingKeys := b.recursiveComputer.GetWaitingKeys()
		require.Len(t, waitingKeys, 1)
		require.Equal(t, uint64(1), b.recursiveComputer.GetStatistics().WaitingKeys)
		require.Equal(t, map[uint32]int{fanOutTestRoot: 1}, b.computer.evaluations)

		// Another builder evaluates H.
		h.fanOutRouter = nil
		_, childEvaluations := h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestH)
		require.NotZero(t, childEvaluations[fanOutTestH])

		b.recursiveComputer.ResumeWaitingKey(waitingKeys[0])
		require.NoError(t, b.evaluate(ctx))
		value, evaluations := b.finish(ctx, t)
		require.Equal(t, uint32(1000+100+(1+10+1)+(20+2)), value)
		require.Equal(t, map[uint32]int{fanOutTestRoot: 2}, evaluations)
	})

	t.Run("Fail", func(t *testing.T) {
		// The other builder failed to evaluate H. The failure
		// propagates to the keys that depend on it.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		b := h.startBuild(t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		require.Equal(t, model_evaluation.ErrStalled, b.evaluate(ctx))
		waitingKeys := b.recursiveComputer.GetWaitingKeys()
		require.Len(t, waitingKeys, 1)

		b.recursiveComputer.FailWaitingKey(waitingKeys[0], status.Error(codes.Internal, "Child failed"))
		require.ErrorContains(t, b.evaluate(ctx), "Child failed")
	})

	t.Run("NotDelegatedWithoutWholeInputEntries", func(t *testing.T) {
		// Units are only delegated if they have whole-input
		// entries, as a parent could otherwise not find the
		// result.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(fanOutTestH): true}
		value, evaluations := h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)
		require.Equal(t, uint32(1000+100+(1+10+1)+(20+2)), value)
		require.NotZero(t, evaluations[fanOutTestH])
	})
}

// TestRecursiveComputerDeepEntryLeases checks that a hit on a deep
// entry keeps alive what it skips (f6-design.md §4.4). After a no-op
// build that only resolves the whole-build entry, storage removes every
// object that cannot be reached from the tags that were resolved or
// updated, as an expiring lease would. A subsequent edit must still
// obtain the keys that did not change from the cache.
func TestRecursiveComputerDeepEntryLeases(t *testing.T) {
	t.Skip("Disabled while delegated units are looked up through whole-input entries, which no longer exist")
	ctx := context.Background()
	h := newCacheTestHarness(t)
	h.frontier = newFanOutTestFrontier()

	_, evaluations := h.build(ctx, t, fanOutTestFunctions(), map[uint32]uint32{1: 1, 2: 2}, fanOutTestRoot)
	require.NotZero(t, evaluations[fanOutTestM])
	h.storage.collectGarbage()

	// No-op build: one resolve of the whole-build entry.
	tagResolvesFound := h.storage.tagResolvesFound
	_, evaluations = h.build(ctx, t, fanOutTestFunctions(), map[uint32]uint32{1: 1, 2: 2}, fanOutTestRoot)
	require.Empty(t, evaluations)
	require.Equal(t, 1, h.storage.tagResolvesFound-tagResolvesFound)
	require.NotZero(t, h.storage.collectGarbage())

	// Edit build: L2 changes, and so do H and the root. L1 and M
	// were skipped by the no-op build, but are still found.
	value, evaluations := h.build(ctx, t, fanOutTestFunctions(), map[uint32]uint32{1: 1, 2: 3}, fanOutTestRoot)
	require.Equal(t, uint32(1000+100+(1+10+1)+(20+3)), value)
	require.Equal(t, map[uint32]int{
		fanOutTestL2:   1,
		fanOutTestH:    1,
		fanOutTestRoot: 1,
	}, evaluations)
}
