package evaluation_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_tag_pb "bonanza.build/pkg/proto/model/tag"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

// fanOutIdentityGraph returns a graph of 111 keys: 30 units in the
// "low" tier depending on eight overridden keys and each other, 60
// keys that are not units, 20 units in the "high" tier depending on
// all of these, and a root in the "top" tier depending on every unit
// in the "high" tier.
func fanOutIdentityGraph() (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), map[uint32]uint32, uint32) {
	const (
		lowCount, plainCount, highCount = 30, 60, 20
		firstLow                        = cacheTestFrontierKeyBase + 100
		firstPlain                      = 1000
		firstHigh                       = cacheTestDeepFrontierKeyBase + 100
		root                            = cacheTestTopKeyBase + 100
	)
	sum := func(offset uint32, dependencies ...uint32) func(get func(uint32) (uint32, bool)) (uint32, bool) {
		return func(get func(uint32) (uint32, bool)) (uint32, bool) {
			v, ok := offset, true
			for _, dependency := range dependencies {
				vDependency, okDependency := get(dependency)
				v = (v*31 + vDependency) % 1000003
				ok = ok && okDependency
			}
			return v, ok
		}
	}
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < lowCount; i++ {
		dependencies := []uint32{i%8 + 1}
		if i >= 3 {
			dependencies = append(dependencies, firstLow+i-3)
		}
		functions[firstLow+i] = sum(i, dependencies...)
	}
	for j := uint32(0); j < plainCount; j++ {
		dependencies := []uint32{firstLow + j%lowCount, firstLow + (j*7)%lowCount}
		if j >= 5 {
			dependencies = append(dependencies, firstPlain+j-5)
		}
		functions[firstPlain+j] = sum(j, dependencies...)
	}
	var rootDependencies []uint32
	for k := uint32(0); k < highCount; k++ {
		dependencies := []uint32{firstPlain + 3*k, firstPlain + 3*k + 1, firstLow + k}
		if k >= 2 {
			dependencies = append(dependencies, firstHigh+k-2)
		}
		functions[firstHigh+k] = sum(k, dependencies...)
		rootDependencies = append(rootDependencies, firstHigh+k)
	}
	functions[root] = sum(0, rootDependencies...)
	overrides := map[uint32]uint32{}
	for i := uint32(1); i <= 8; i++ {
		overrides[i] = i * 3
	}
	return functions, overrides, root
}

// fanOutBuildOutcome summarizes a build performed by
// fanOutBuild().
type fanOutBuildOutcome struct {
	value uint32
	// What every RecursiveComputer involved in the build stored.
	storedResults []map[object.LocalReference]model_evaluation.StoredResult
	// The number of calls into the evaluation function, summed over
	// all RecursiveComputers, and the number of those that yielded
	// a value.
	computeCalls       int
	computeCompletions int
	// The number of keys of the coordinator's RecursiveComputer.
	keys       uint64
	statistics model_evaluation.FanOutCoordinatorStatistics
	// The number of key states created by the RecursiveComputers
	// of all task runs.
	taskKeyStates uint64
	// Summed over all RecursiveComputers: the number of deep
	// entries of units that written deep entries do not refer to,
	// and the largest height of a deep entry written.
	uncoveredDeepEntryReferences uint64
	maximumDeepEntryHeight       int
}

// addStatistics adds the statistics of a RecursiveComputer that took
// part in a build to its outcome.
func (o *fanOutBuildOutcome) addStatistics(statistics model_evaluation.RecursiveComputerStatistics) {
	o.uncoveredDeepEntryReferences += statistics.UncoveredDeepEntryReferences
	o.maximumDeepEntryHeight = max(o.maximumDeepEntryHeight, statistics.MaximumDeepEntryHeight)
}

// fanOutBuild performs a build with a coordinator, whose
// RecursiveComputer uses the provided router. Tasks are evaluated in
// the same process, with the given number of tasks running
// concurrently.
func (h *cacheTestHarness) fanOutBuild(
	ctx context.Context,
	t *testing.T,
	functions map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool),
	overrides map[uint32]uint32,
	root uint32,
	router model_evaluation.FanOutRouter,
	concurrency int,
	maximumBatchSize int,
) fanOutBuildOutcome {
	var outcome fanOutBuildOutcome
	var lock sync.Mutex
	var computers []*cacheTestComputer
	runner := &model_evaluation.InProcessFanOutBatchRunner[object.LocalReference, model_core.ReferenceMetadata]{
		NewRecursiveComputer: func() (*model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], model_evaluation.RecursiveComputerEvaluationQueues[object.LocalReference, model_core.ReferenceMetadata], error) {
			computer := &cacheTestComputer{
				functions:   functions,
				evaluations: map[uint32]int{},
			}
			lock.Lock()
			computers = append(computers, computer)
			lock.Unlock()
			rc, queues := h.newRecursiveComputer(t, computer, overrides)
			return rc, queues, nil
		},
		UploadConcurrency: 2,
		OnCompletion: func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			lock.Lock()
			outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults())
			statistics := rc.GetStatistics()
			outcome.taskKeyStates += statistics.Keys
			outcome.addStatistics(statistics)
			lock.Unlock()
		},
	}

	h.fanOutRouter = router
	b := h.startBuild(t, functions, overrides, root)
	h.fanOutRouter = nil
	coordinator := model_evaluation.NewFanOutCoordinator(b.recursiveComputer, runner, concurrency, maximumBatchSize)
	require.NoError(t, program.RunLocal(ctx, func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		b.queues.ProcessAllEvaluatableKeys(dependenciesGroup, b.recursiveComputer)
		return coordinator.WaitForEvaluation(ctx, []*model_evaluation.KeyState[object.LocalReference, model_core.ReferenceMetadata]{b.probeKeyState})
	}))
	h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		outcome.storedResults = append(outcome.storedResults, rc.GetStoredResults())
		statistics := rc.GetStatistics()
		outcome.keys = statistics.Keys
		outcome.addStatistics(statistics)
	}
	value, evaluations := b.finish(ctx, t)
	h.afterUpload = nil

	outcome.value = value
	for _, count := range evaluations {
		outcome.computeCalls += count
	}
	for _, count := range b.computer.completions {
		outcome.computeCompletions += count
	}
	for _, computer := range computers {
		for _, count := range computer.evaluations {
			outcome.computeCalls += count
		}
		for _, count := range computer.completions {
			outcome.computeCompletions += count
		}
	}
	outcome.statistics = coordinator.GetStatistics()
	return outcome
}

// countStoredResultMismatches compares what was stored by a build
// whose evaluation was fanned out against what a single
// RecursiveComputer stored. It returns the number of keys of the
// latter for which any RecursiveComputer of the former stored a
// different result, or none stored a result.
func countStoredResultMismatches(expected map[object.LocalReference]model_evaluation.StoredResult, actual []map[object.LocalReference]model_evaluation.StoredResult) (int, int) {
	mismatches, missing := 0, 0
	for keyReference, expectedResult := range expected {
		found, mismatch := false, false
		for _, results := range actual {
			if result, ok := results[keyReference]; ok {
				found = true
				if result.ValueFingerprint != expectedResult.ValueFingerprint || result.LookupResultReference != expectedResult.LookupResultReference {
					mismatch = true
				}
			}
		}
		if mismatch {
			mismatches++
		}
		if !found {
			missing++
		}
	}
	for _, results := range actual {
		for keyReference := range results {
			if _, ok := expected[keyReference]; !ok {
				mismatches++
			}
		}
	}
	return mismatches, missing
}

// TestFanOutIdentity checks that a build whose evaluation is fanned out
// across several evaluators stores the same results as a build
// evaluated by a single RecursiveComputer: for every key, the same
// value fingerprint and the same LookupResult (fanout-design.md §10).
// It also reports the duplication factor and the number of task runs
// per 1,000 keys, and checks that collapsed mode performs the same
// work as a single RecursiveComputer.
func TestFanOutIdentity(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()

	// Baseline: a single RecursiveComputer.
	hSingle := newCacheTestHarness(t)
	hSingle.frontier = newFanOutTestFrontier()
	var single fanOutBuildOutcome
	hSingle.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		single.storedResults = append(single.storedResults, rc.GetStoredResults())
		single.keys = rc.GetStatistics().Keys
	}
	b := hSingle.startBuild(t, functions, overrides, root)
	require.NoError(t, b.evaluate(ctx))
	value, evaluations := b.finish(ctx, t)
	single.value = value
	for _, count := range evaluations {
		single.computeCalls += count
	}
	for _, count := range b.computer.completions {
		single.computeCompletions += count
	}
	expected := single.storedResults[0]
	require.Equal(t, int(single.keys)-len(overrides), len(expected))

	t.Run("Force", func(t *testing.T) {
		// Every unit is delegated, in batches of one unit, or
		// of up to 64 units that are ready at the same time.
		for _, configuration := range []struct{ concurrency, maximumBatchSize int }{{2, 1}, {4, 1}, {2, 64}, {4, 64}} {
			concurrency := configuration.concurrency
			h := newCacheTestHarness(t)
			h.frontier = newFanOutTestFrontier()
			router := model_evaluation.NewEscalatingFanOutRouter(1)
			router.Escalate("test")
			outcome := h.fanOutBuild(ctx, t, functions, overrides, root, router, concurrency, configuration.maximumBatchSize)
			require.Equal(t, single.value, outcome.value)

			mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
			require.Zero(t, mismatches)
			require.Zero(t, missing)
			// Every unit is delegated: 30 in the "low"
			// tier, 20 in the "high" tier and the root.
			require.Equal(t, uint64(51), outcome.statistics.Tasks)
			t.Logf(
				"force, %d evaluators, batches of up to %d units: %d mismatches, duplication factor %.2f (%d/%d evaluations yielding a value; %.2f counting calls that returned missing dependencies, %d/%d), %d task runs (%d unit runs) for %d units, %.0f task runs per 1,000 keys, %d tags stored against %d, %.2f key states of tasks per key of a single build",
				concurrency,
				configuration.maximumBatchSize,
				mismatches,
				float64(outcome.computeCompletions)/float64(single.computeCompletions),
				outcome.computeCompletions,
				single.computeCompletions,
				float64(outcome.computeCalls)/float64(single.computeCalls),
				outcome.computeCalls,
				single.computeCalls,
				outcome.statistics.TaskRuns,
				outcome.statistics.UnitRuns,
				outcome.statistics.Tasks,
				float64(outcome.statistics.TaskRuns)*1000/float64(single.keys),
				len(h.storage.tags),
				len(hSingle.storage.tags),
				float64(outcome.taskKeyStates)/float64(single.keys),
			)
		}
	})

	t.Run("Escalated", func(t *testing.T) {
		// After escalating, the coordinator keeps half of the
		// units, and delegates the others.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		router := model_evaluation.NewEscalatingFanOutRouter(2)
		router.Escalate("test")
		outcome := h.fanOutBuild(ctx, t, functions, overrides, root, router, 2, 1)
		require.Equal(t, single.value, outcome.value)
		mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
		require.Zero(t, mismatches)
		require.Zero(t, missing)
		require.Less(t, outcome.statistics.Tasks, uint64(51))
		t.Logf("escalated, keeping half: %d tasks, %d task runs, duplication factor %.2f (%.2f counting calls)", outcome.statistics.Tasks, outcome.statistics.TaskRuns, float64(outcome.computeCompletions)/float64(single.computeCompletions), float64(outcome.computeCalls)/float64(single.computeCalls))
	})

	t.Run("Collapsed", func(t *testing.T) {
		// Without escalating, the coordinator is the only
		// evaluator, and performs exactly the work of a single
		// RecursiveComputer.
		h := newCacheTestHarness(t)
		h.frontier = newFanOutTestFrontier()
		outcome := h.fanOutBuild(ctx, t, functions, overrides, root, model_evaluation.NewEscalatingFanOutRouter(2), 2, 1)
		require.Equal(t, single.value, outcome.value)
		mismatches, missing := countStoredResultMismatches(expected, outcome.storedResults)
		require.Zero(t, mismatches)
		require.Zero(t, missing)
		require.Zero(t, outcome.statistics.TaskRuns)
		// The number of calls that return missing dependencies
		// depends on timing, even for a single
		// RecursiveComputer. Only compare evaluations that
		// yielded a value.
		require.Equal(t, single.computeCompletions, outcome.computeCompletions)
		require.Equal(t, hSingle.storage.tagResolves, h.storage.tagResolves)
		require.Equal(t, hSingle.storage.tagUpdates, h.storage.tagUpdates)
		t.Logf("collapsed: evaluations %d against %d, resolves %d against %d, tags written %d against %d", outcome.computeCompletions, single.computeCompletions, h.storage.tagResolves, hSingle.storage.tagResolves, h.storage.tagUpdates, hSingle.storage.tagUpdates)
	})

	t.Run("NoOp", func(t *testing.T) {
		// Building the same inputs again, with a single builder
		// and in collapsed mode, only resolves the whole-build
		// entry of the root, as without fan-out
		// (TestRecursiveComputerCacheDeepEntries). Every build
		// uses another probe key, which is never found.
		for _, collapsed := range []bool{false, true} {
			h := newCacheTestHarness(t)
			h.frontier = newFanOutTestFrontier()
			h.build(ctx, t, functions, overrides, root)
			resolvesFound, updates := h.storage.tagResolvesFound, h.storage.tagUpdates
			var outcome fanOutBuildOutcome
			if collapsed {
				outcome = h.fanOutBuild(ctx, t, functions, overrides, root, model_evaluation.NewEscalatingFanOutRouter(2), 2, 64)
			} else {
				var evaluations map[uint32]int
				outcome.value, evaluations = h.build(ctx, t, functions, overrides, root)
				require.Empty(t, evaluations)
			}
			require.Equal(t, single.value, outcome.value)
			require.Equal(t, 1, h.storage.tagResolvesFound-resolvesFound)
			t.Logf("no-op, collapsed %t: %d tags resolved successfully, %d written", collapsed, h.storage.tagResolvesFound-resolvesFound, h.storage.tagUpdates-updates)
		}
	})
}

// TestFanOutNotInTagKey checks that Action.fan_out does not affect the
// tag keys under which results are stored, as it only contains
// scheduling data.
func TestFanOutNotInTagKey(t *testing.T) {
	withoutFanOut := protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).Build())
	withFanOut := protorecord.ToView((&model_evaluation_pb.ActionBuilder{}).
		SetFanOut((&model_evaluation_pb.FanOutBuilder{}).Build()).
		Build())
	require.False(t, withoutFanOut.GetFanOut().IsSet())
	require.True(t, withFanOut.GetFanOut().IsSet())

	frontier := newFanOutTestFrontier()
	commonTagKeyData := (&model_tag_pb.CommonKeyDataBuilder{}).Build()
	require.Equal(
		t,
		util.Must(protorecord.Marshal(model_evaluation.NewActionTagKeyData(commonTagKeyData, withoutFanOut, []byte("overrides"), 64, frontier).Build())),
		util.Must(protorecord.Marshal(model_evaluation.NewActionTagKeyData(commonTagKeyData, withFanOut, []byte("overrides"), 64, frontier).Build())),
	)
}

// TestFanOutStoredTags (P1) checks that what a build stores does not
// depend on scheduling, or on which entries yielded hits: a cold build
// by a single RecursiveComputer, a build by a single RecursiveComputer
// that obtains some units through their deep entries, and builds whose
// units are all delegated store the same tags, and the tags of content
// results refer to the same objects.
func TestFanOutStoredTags(t *testing.T) {
	ctx := context.Background()
	functions, overrides, root := fanOutIdentityGraph()
	newHarness := func() *cacheTestHarness {
		return newFanOutPrinciplesHarness(t, newCacheTestStorage())
	}

	hCold := newHarness()
	coldValue, _ := hCold.build(ctx, t, functions, overrides, root)
	cold := hCold.getStoredLookupResults(ctx, t, nil)

	t.Run("UnitsHitBefore", func(t *testing.T) {
		// Evaluate two units of the "high" tier first, so that
		// the build obtains them through their deep entries.
		prebuilds := []uint32{cacheTestDeepFrontierKeyBase + 100 + 13, cacheTestDeepFrontierKeyBase + 100 + 7}
		prebuild := func(h *cacheTestHarness) {
			for i, prebuildRoot := range prebuilds {
				h.probeName = fmt.Sprintf("prebuild-%d", i)
				h.build(ctx, t, functions, overrides, prebuildRoot)
			}
			h.probeName = "probe"
		}

		hPrebuildsOnly := newHarness()
		prebuild(hPrebuildsOnly)
		expected := hPrebuildsOnly.getStoredLookupResults(ctx, t, nil)
		for keyHash, result := range cold {
			expected[keyHash] = result
		}

		h := newHarness()
		prebuild(h)
		tagResolvesFound := h.storage.tagResolvesFound
		value, evaluations := h.build(ctx, t, functions, overrides, root)
		require.Equal(t, coldValue, value)
		require.NotZero(t, h.storage.tagResolvesFound-tagResolvesFound)
		require.Zero(t, evaluations[cacheTestDeepFrontierKeyBase+100+13])
		requireIdenticalStoredLookupResults(t, expected, h.getStoredLookupResults(ctx, t, nil), "units hit before")
	})

	t.Run("Force", func(t *testing.T) {
		for _, configuration := range []struct{ concurrency, maximumBatchSize int }{{2, 1}, {4, 1}, {2, 64}, {4, 64}} {
			h := newHarness()
			outcome := h.fanOutBuild(ctx, t, functions, overrides, root, forceRouter(), configuration.concurrency, configuration.maximumBatchSize)
			require.Equal(t, coldValue, outcome.value)
			requireIdenticalStoredLookupResults(t, cold, h.getStoredLookupResults(ctx, t, nil), "force, %d evaluators, batches of up to %d units", configuration.concurrency, configuration.maximumBatchSize)
		}
	})
}
