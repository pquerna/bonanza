package evaluation

import (
	"context"
	"runtime/metrics"
	"sync"
	"time"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/prometheus/client_golang/prometheus"
)

// PROTOTYPE: instrumentation of the memory used by RecursiveComputer
// (fanout-design.md §11, stage 0).
//
// The number of keys of each type is counted as keys are created. The
// number of blocked keys, and the heap in use relative to the number
// of keys, are sampled while an action is being evaluated. The peaks
// of the most recent action are exported as gauges, so that the bytes
// used per key can be read after a build.

var (
	statisticsPrometheusMetrics sync.Once

	keysCreatedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "keys_created_total",
			Help:      "Number of key states created by RecursiveComputer, by key type.",
		},
		[]string{"type"},
	)
	keyStatesCurrent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "key_states",
			Help:      "Number of key states of the action currently being evaluated, by state, as of the last sample.",
		},
		[]string{"state"},
	)
	heapObjectsBytesCurrent = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "heap_objects_bytes",
			Help:      "Heap memory occupied by objects, as of the last sample taken while evaluating an action.",
		},
	)
	actionPeakValues = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "action_peak",
			Help:      "Peak values observed while evaluating the most recent action: blocked_keys, key_states, heap_objects_bytes (above the heap at the start of the action), key_states_at_peak_heap, and heap_bytes_per_key (heap above the start of the action, divided by the number of key states, at the sample where that heap was largest).",
		},
		[]string{"value"},
	)
	actionHeapBytesPerKey = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "action_peak_heap_bytes_per_key",
			Help:      "Per action: heap above the start of the action divided by the number of key states, at the sample where the heap was largest.",
			Buckets:   prometheus.ExponentialBuckets(64, 2, 12),
		},
	)

	keysCreatedCounters sync.Map

	// MEASUREMENT ONLY (docs/query-measurements.md): number of calls
	// into ComputeValue() and the time spent in them, by key type
	// and outcome (ok, missing_dependency, failed). A key that is
	// restarted N times due to missing dependencies is counted N+1
	// times.
	computationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computations_total",
			Help:      "MEASUREMENT ONLY: number of calls to ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
	computationSecondsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "computation_seconds_total",
			Help:      "MEASUREMENT ONLY: wall time spent in ComputeValue(), by key type and outcome.",
		},
		[]string{"type", "outcome"},
	)
)

// countComputation records a call to ComputeValue(). MEASUREMENT ONLY.
func countComputation(keyTypeName, outcome string, d time.Duration) {
	computationsTotal.WithLabelValues(keyTypeName, outcome).Inc()
	computationSecondsTotal.WithLabelValues(keyTypeName, outcome).Add(d.Seconds())
}

func registerStatisticsMetrics() {
	statisticsPrometheusMetrics.Do(func() {
		prometheus.MustRegister(keysCreatedTotal)
		prometheus.MustRegister(keyStatesCurrent)
		prometheus.MustRegister(heapObjectsBytesCurrent)
		prometheus.MustRegister(actionPeakValues)
		prometheus.MustRegister(actionHeapBytesPerKey)
		prometheus.MustRegister(computationsTotal)
		prometheus.MustRegister(computationSecondsTotal)
	})
}

// countKeyCreated increments the number of keys created of a given
// type.
func countKeyCreated(keyTypeName string) {
	counter, ok := keysCreatedCounters.Load(keyTypeName)
	if !ok {
		counter, _ = keysCreatedCounters.LoadOrStore(keyTypeName, keysCreatedTotal.WithLabelValues(keyTypeName))
	}
	counter.(prometheus.Counter).Inc()
}

// RecursiveComputerStatistics contains counters on the number of
// keys that RecursiveComputer tracks, and their states.
type RecursiveComputerStatistics struct {
	// Number of key states, including the ones of overridden keys.
	Keys uint64
	// Number of keys that are blocked on another key.
	BlockedKeys uint64
	// Highest number of keys that were blocked at the same time.
	PeakBlockedKeys uint64
	// Number of keys queued for evaluation.
	EvaluatableKeys uint64
	// Number of keys currently being evaluated.
	EvaluatingKeys uint64
	// Number of keys that are evaluated or being uploaded.
	EvaluatedKeys uint64
	// Number of keys whose evaluation and upload completed.
	CompletedKeys uint64
	// PROTOTYPE: number of keys that wait for another builder to
	// evaluate them (fan-out).
	WaitingKeys uint64
	// PROTOTYPE: number of deep entries of units that deep entries
	// written do not refer to, as they are too tall.
	UncoveredDeepEntryReferences uint64
	// PROTOTYPE: largest height of a deep entry written.
	MaximumDeepEntryHeight int
}

// GetStatistics returns counters on the number of keys that the
// RecursiveComputer tracks.
func (rc *RecursiveComputer[TReference, TMetadata]) GetStatistics() RecursiveComputerStatistics {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return RecursiveComputerStatistics{
		Keys:            uint64(len(rc.keys)),
		BlockedKeys:     rc.blockedKeys.count,
		PeakBlockedKeys: rc.blockedKeys.peakCount,
		EvaluatableKeys: rc.evaluatableKeysCount,
		EvaluatingKeys:  rc.evaluatingKeys.count,
		EvaluatedKeys:   rc.evaluatedKeys.count + rc.uploadingKeys.count,
		CompletedKeys:   rc.completedKeysCount,
		WaitingKeys:     rc.waitingKeys.count,

		UncoveredDeepEntryReferences: rc.uncoveredDeepEntryReferences,
		MaximumDeepEntryHeight:       rc.maximumDeepEntryHeight,
	}
}

// readHeapObjectsBytes returns the number of bytes of heap memory
// occupied by objects, including ones that are unreachable but not yet
// swept. This is cheaper to obtain than runtime.ReadMemStats(), as it
// does not stop the world.
func readHeapObjectsBytes() uint64 {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return sample[0].Value.Uint64()
}

// statisticsSource is implemented by RecursiveComputer.
type statisticsSource interface {
	GetStatistics() RecursiveComputerStatistics
}

// sampleStatisticsDuringAction periodically samples the statistics of
// a RecursiveComputer and the size of the heap while an action is
// being evaluated. When the context is done, the peaks are exported.
func sampleStatisticsDuringAction(ctx context.Context, clock clock.Clock, interval time.Duration, rc statisticsSource) {
	registerStatisticsMetrics()
	baseline := readHeapObjectsBytes()
	var peakHeapBytes, keysAtPeakHeap, peakKeys uint64
	var stats RecursiveComputerStatistics
	sample := func() {
		stats = rc.GetStatistics()
		heapBytes := readHeapObjectsBytes()
		heapObjectsBytesCurrent.Set(float64(heapBytes))
		keyStatesCurrent.WithLabelValues("All").Set(float64(stats.Keys))
		keyStatesCurrent.WithLabelValues("Blocked").Set(float64(stats.BlockedKeys))
		keyStatesCurrent.WithLabelValues("Evaluatable").Set(float64(stats.EvaluatableKeys))
		keyStatesCurrent.WithLabelValues("Evaluating").Set(float64(stats.EvaluatingKeys))
		keyStatesCurrent.WithLabelValues("Evaluated").Set(float64(stats.EvaluatedKeys))
		keyStatesCurrent.WithLabelValues("Completed").Set(float64(stats.CompletedKeys))
		keyStatesCurrent.WithLabelValues("Waiting").Set(float64(stats.WaitingKeys))
		if heapBytes > baseline && heapBytes-baseline > peakHeapBytes {
			peakHeapBytes = heapBytes - baseline
			keysAtPeakHeap = stats.Keys
		}
		peakKeys = max(peakKeys, stats.Keys)
	}
	for {
		t, tChan := clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			sample()
			actionPeakValues.WithLabelValues("blocked_keys").Set(float64(stats.PeakBlockedKeys))
			actionPeakValues.WithLabelValues("key_states").Set(float64(peakKeys))
			actionPeakValues.WithLabelValues("heap_objects_bytes").Set(float64(peakHeapBytes))
			actionPeakValues.WithLabelValues("key_states_at_peak_heap").Set(float64(keysAtPeakHeap))
			if keysAtPeakHeap > 0 {
				bytesPerKey := float64(peakHeapBytes) / float64(keysAtPeakHeap)
				actionPeakValues.WithLabelValues("heap_bytes_per_key").Set(bytesPerKey)
				actionHeapBytesPerKey.Observe(bytesPerKey)
			}
			return
		case <-tChan:
			sample()
		}
	}
}
