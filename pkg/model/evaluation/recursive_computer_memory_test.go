package evaluation_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"testing"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

// memoryTestKeysCount is the number of keys of the graph used by
// TestRecursiveComputerKeyStateMemory, apart from its inputs.
const memoryTestKeysCount = 20000

// memoryTestGraph returns the functions of a graph of
// memoryTestKeysCount frontier keys. Each key depends on the previous
// one, one further down, and one of ten overridden keys.
func memoryTestGraph() (map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool), map[uint32]uint32, uint32) {
	const first = cacheTestFrontierKeyBase + 1000
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){}
	for i := uint32(0); i < memoryTestKeysCount; i++ {
		key := first + i
		functions[key] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, ok := uint32(0), true
			dependencies := []uint32{1 + key%10}
			if i >= 1 {
				dependencies = append(dependencies, key-1)
			}
			if i >= 7 {
				dependencies = append(dependencies, key-7)
			}
			for _, dependency := range dependencies {
				v, okDependency := get(dependency)
				sum += v
				ok = ok && okDependency
			}
			return sum % 1000003, ok
		}
	}
	overrides := map[uint32]uint32{}
	for i := uint32(1); i <= 10; i++ {
		overrides[i] = i
	}
	return functions, overrides, first + memoryTestKeysCount - 1
}

// measureRetainedBytesPerKey performs a build and returns the number of
// bytes of heap that the RecursiveComputer retains after all results
// have been uploaded, divided by the number of keys it tracks.
func measureRetainedBytesPerKey(ctx context.Context, t *testing.T, h *cacheTestHarness) (float64, model_evaluation.RecursiveComputerStatistics) {
	functions, overrides, root := memoryTestGraph()
	var recursiveComputer *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]
	h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
		recursiveComputer = rc
	}
	_, evaluations := h.build(ctx, t, functions, overrides, root)
	h.afterUpload = nil

	var stats runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&stats)
	withComputer := stats.HeapAlloc
	if directory := os.Getenv("TEST_UNDECLARED_OUTPUTS_DIR"); directory != "" && os.Getenv("MEMORY_TEST_PROFILE") != "" {
		f, err := os.Create(filepath.Join(directory, fmt.Sprintf("heap-%d.pprof", h.builds)))
		require.NoError(t, err)
		require.NoError(t, pprof.WriteHeapProfile(f))
		require.NoError(t, f.Close())
	}
	statistics := recursiveComputer.GetStatistics()
	recursiveComputer = nil
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&stats)
	withoutComputer := stats.HeapAlloc
	if directory := os.Getenv("TEST_UNDECLARED_OUTPUTS_DIR"); directory != "" && os.Getenv("MEMORY_TEST_PROFILE") != "" {
		f, err := os.Create(filepath.Join(directory, fmt.Sprintf("heap-%d-without.pprof", h.builds)))
		require.NoError(t, err)
		require.NoError(t, pprof.WriteHeapProfile(f))
		require.NoError(t, f.Close())
	}
	require.Greater(t, withComputer, withoutComputer)

	// Exclude the test's own data, which the computer refers to.
	runtime.KeepAlive(functions)
	runtime.KeepAlive(evaluations)
	return float64(withComputer-withoutComputer) / float64(statistics.Keys), statistics
}

// TestRecursiveComputerKeyStateMemory measures the heap retained per
// key by a RecursiveComputer after evaluating a graph of frontier keys
// and uploading the results (cold), and after a second build that
// obtains every key from the cache (warm). The numbers are logged, so
// that changes to the key state can be compared
// (fanout-design.md §11, stages 0 and 1).
func TestRecursiveComputerKeyStateMemory(t *testing.T) {
	ctx := context.Background()
	h := newCacheTestHarness(t)
	h.frontier = cacheTestFrontier

	coldBytesPerKey, coldStatistics := measureRetainedBytesPerKey(ctx, t, h)
	require.Equal(t, uint64(memoryTestKeysCount+10+1), coldStatistics.Keys)
	require.Zero(t, coldStatistics.BlockedKeys)
	require.NotZero(t, coldStatistics.PeakBlockedKeys)
	t.Logf("cold: %.0f bytes per key, %d keys, peak blocked keys %d", coldBytesPerKey, coldStatistics.Keys, coldStatistics.PeakBlockedKeys)

	warmBytesPerKey, warmStatistics := measureRetainedBytesPerKey(ctx, t, h)
	require.Equal(t, uint64(memoryTestKeysCount+10+1), warmStatistics.Keys)
	t.Logf("warm: %.0f bytes per key, %d keys, peak blocked keys %d", warmBytesPerKey, warmStatistics.Keys, warmStatistics.PeakBlockedKeys)

	// Before key states were reduced to stubs after upload, and key
	// messages were stored compactly, this was 831 and 1,926 bytes.
	// Allow for noise when other tests run in the same process.
	require.Less(t, coldBytesPerKey, 700.0)
	require.Less(t, warmBytesPerKey, 700.0)
}

// TestRecursiveComputerDepthFirstAdmission checks that queueing keys
// last in, first out bounds the number of keys that are blocked at the
// same time on a wide graph: a root depending on many keys, each of
// which depends on its own set of keys. First in, first out blocks
// every key of the middle layer at once.
func TestRecursiveComputerDepthFirstAdmission(t *testing.T) {
	ctx := context.Background()
	const middleCount, childrenCount = 1000, 10
	const root, firstMiddle, firstChild = 100, 1000, 100000
	functions := map[uint32]func(get func(uint32) (uint32, bool)) (uint32, bool){
		root: func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, ok := uint32(0), true
			for i := uint32(0); i < middleCount; i++ {
				v, okDependency := get(firstMiddle + i)
				sum += v
				ok = ok && okDependency
			}
			return sum, ok
		},
	}
	for i := uint32(0); i < middleCount; i++ {
		functions[firstMiddle+i] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
			sum, ok := uint32(0), true
			for j := uint32(0); j < childrenCount; j++ {
				v, okDependency := get(firstChild + i*childrenCount + j)
				sum += v
				ok = ok && okDependency
			}
			return sum, ok
		}
		for j := uint32(0); j < childrenCount; j++ {
			functions[firstChild+i*childrenCount+j] = func(get func(uint32) (uint32, bool)) (uint32, bool) {
				return get(1)
			}
		}
	}

	peakBlockedKeys := map[bool]uint64{}
	for _, depthFirst := range []bool{false, true} {
		h := newCacheTestHarness(t)
		h.depthFirstAdmission = &depthFirst
		h.afterUpload = func(rc *model_evaluation.RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata]) {
			peakBlockedKeys[depthFirst] = rc.GetStatistics().PeakBlockedKeys
		}
		value, _ := h.build(ctx, t, functions, map[uint32]uint32{1: 1}, root)
		require.Equal(t, uint32(middleCount*childrenCount), value)
	}
	t.Logf("peak blocked keys: first in, first out %d; depth first %d", peakBlockedKeys[false], peakBlockedKeys[true])
	require.Greater(t, peakBlockedKeys[false], uint64(middleCount/2))
	require.Less(t, peakBlockedKeys[true], peakBlockedKeys[false]/4)
}

// TestRecursiveComputerProgressWhileUploading calls GetProgress()
// continuously while keys are evaluated and uploaded. Keys drop their
// evaluation state once uploaded, which GetProgress() must not read
// after releasing the lock.
func TestRecursiveComputerProgressWhileUploading(t *testing.T) {
	ctx := context.Background()
	h := newCacheTestHarness(t)
	h.frontier = cacheTestFrontier
	functions, overrides, root := memoryTestGraph()
	b := h.startBuild(t, functions, overrides, root)

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
			}
			progress, err := b.recursiveComputer.GetProgress(ctx)
			require.NoError(t, err)
			progress.Discard()
		}
	}()
	require.NoError(t, b.evaluate(ctx))
	b.finish(ctx, t)
	close(done)
	<-stopped
}
