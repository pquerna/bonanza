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

// fanOutTestFrontier is a frontier of four tiers, shaped like the
// global frontier of pkg/model/analysis. Keys in the "source" tier have
// no deep entries, so they are not delegated. Keys in the "low" tier
// have deep entries that stop at the "source" tier and at their own
// tier, like the execution tier. Keys in the "high" tier have deep
// entries that stop at the "source" and "low" tiers, but not their own,
// like the analysis tier. Keys in the "top" tier have a whole-build
// entry, and entries for each tier below them.
var fanOutTestFrontier = model_evaluation.NewFrontier(
	[]model_evaluation.FrontierTier{
		{
			Name:     "source",
			KeyTypes: []string{"google.protobuf.DoubleValue"},
		},
		{
			Name:         "low",
			KeyTypes:     []string{"google.protobuf.Int64Value"},
			DeepStopSets: [][]string{{"source", "low"}},
		},
		{
			Name:         "high",
			KeyTypes:     []string{"google.protobuf.UInt64Value"},
			DeepStopSets: [][]string{{"source", "low"}},
		},
		{
			Name:     "top",
			KeyTypes: []string{"google.protobuf.Int32Value"},
			DeepStopSets: [][]string{
				{},
				{"source"},
				{"source", "low"},
				{"source", "low", "high"},
			},
		},
	},
)

// newFanOutTestFrontier returns the frontier used by the fan-out tests.
func newFanOutTestFrontier() *model_evaluation.Frontier {
	return fanOutTestFrontier
}

// fanOutTestRouter delegates a fixed set of keys.
type fanOutTestRouter map[object.LocalReference]bool

func (r fanOutTestRouter) ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool {
	return r[keyReference]
}

func TestRecursiveComputerOutcomesStopAtUnits(t *testing.T) {
	// With a frontier, the outcomes of a build stop at units, so
	// that they do not depend on how a unit was obtained
	// (fanout-design.md §3.2, item 4).
	ctx := context.Background()
	overrides := map[uint32]uint32{1: 1, 2: 2}
	outcomesCount := map[bool]int{}
	for _, withFrontier := range []bool{false, true} {
		h := newCacheTestHarness(t)
		if withFrontier {
			h.frontier = newFanOutTestFrontier()
		}
		h.inspect = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			rootKeyState, err := rc.GetOrCreateKeyState(cacheTestKey(fanOutTestRoot))
			require.NoError(t, err)
			outcomes, err := rc.GetEvaluations(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{rootKeyState})
			require.NoError(t, err)
			outcomesCount[withFrontier] = len(outcomes.Message)
			outcomes.Discard()
		}
		h.build(ctx, t, fanOutTestFunctions(), overrides, fanOutTestRoot)
	}
	// The root and H, but nothing below H.
	require.Equal(t, 2, outcomesCount[true])
	require.Greater(t, outcomesCount[false], outcomesCount[true])
}

func TestRecursiveComputerWaitingKeys(t *testing.T) {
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

	t.Run("NotDelegatedWithoutDeepEntries", func(t *testing.T) {
		// Units are only delegated if their tier has deep
		// entries, as a parent could otherwise not find the
		// result (fanout-design-review.md, D5). S is part of
		// the "source" tier, which has none.
		const keyS = cacheTestSourceKeyBase + 1
		functions := fanOutTestFunctions()
		functions[keyS] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(1)
			return v + 5, ok
		}
		functions[fanOutTestL1] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := get(keyS)
			return v + 10, ok
		}
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		h.fanOutRouter = fanOutTestRouter{cacheTestKeyReference(keyS): true}
		value, evaluations := h.build(ctx, t, functions, overrides, fanOutTestRoot)
		require.Equal(t, uint32(1000+100+(1+10+5+1)+(20+2)), value)
		require.NotZero(t, evaluations[keyS])
	})
}
