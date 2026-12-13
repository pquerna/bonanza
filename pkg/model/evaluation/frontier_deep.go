package evaluation

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/prometheus/client_golang/prometheus"
)

// PROTOTYPE: deep entries for the global frontier set (f6-design.md
// §4, frontier-set.md §6).
//
// A deep entry of key K for stop set S is a tag whose key contains K,
// the scope DEEP, a hash of S, and a hash of the values of the keys in
// the cut of K for S. It refers to the LookupResult containing K's
// graphlet. A hit validates everything between K and the cut, which
// therefore doesn't need to be looked up.
//
// The keys in the cut are stored as advice under a second tag having
// scope DEEP_CUT. A lookup resolves this tag, evaluates the keys in
// the cut (which may themselves have deep entries), and resolves the
// deep entry. On a miss, the next finer stop set is tried, and
// eventually today's lookups of the initial entry, graphlet and value.
//
// The cut is computed by walking the hoisted dependencies of evaluated
// keys, stopping at overridden keys and keys whose tier is part of the
// stop set. This is valid because keys whose types are part of the
// frontier are never nested: every path from a key to a key in its cut
// passes through its hoisted dependencies.

var (
	frontierPrometheusMetrics sync.Once

	frontierDeepLookupsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_lookups_total",
			Help:      "Number of lookups of deep entries, by kind of key, stop set and outcome.",
		},
		[]string{"key", "stop_set", "outcome"},
	)
	frontierDeepEntriesWrittenTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_entries_written_total",
			Help:      "Number of deep entries and lists of keys in cuts written, by kind of key, stop set and what was written. \"Uncovered\" counts deep entries of units that a written entry does not refer to, as they are too tall.",
		},
		[]string{"key", "stop_set", "written"},
	)
	frontierDeepEntryHeight = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "frontier_deep_entry_height",
			Help:      "Height of the objects of deep entries written, by kind of key and stop set.",
			Buckets:   prometheus.ExponentialBuckets(1, 2, 9),
		},
		[]string{"key", "stop_set"},
	)
)

func registerFrontierMetrics() {
	frontierPrometheusMetrics.Do(func() {
		prometheus.MustRegister(frontierDeepLookupsTotal)
		prometheus.MustRegister(frontierDeepEntriesWrittenTotal)
		prometheus.MustRegister(frontierDeepEntryHeight)
	})
}

func (rc *RecursiveComputer[TReference, TMetadata]) getMetricsKeyLabel(ks *KeyState[TReference, TMetadata]) string {
	return rc.frontier.tiers[ks.tier].Name
}

// getDeepStopSets returns the stop sets for which a key has deep
// entries, ordered from coarse to fine.
func (rc *RecursiveComputer[TReference, TMetadata]) getDeepStopSets(ks *KeyState[TReference, TMetadata]) []*StopSet {
	f := rc.frontier
	if f == nil {
		return nil
	}
	if ks.tier >= 0 {
		return f.tierStopSets[ks.tier]
	}
	return nil
}

func (rc *RecursiveComputer[TReference, TMetadata]) getDeepTagKeyHash(ks *KeyState[TReference, TMetadata], scope model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_Scope, stopSet *StopSet, dependenciesHash []byte) (model_tag.DecodableKeyHash, error) {
	return rc.getCacheLookupTagKeyHash(
		ks,
		(&model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookupBuilder{}).
			SetScope(scope).
			SetDependenciesHash(dependenciesHash).
			SetStopSetHash(stopSet.hash[:]),
	)
}

// getSortedOverriddenKeysLocked returns the keys for which overrides
// are present, sorted by key reference. This is used as the cut of the
// empty stop set.
func (rc *RecursiveComputer[TReference, TMetadata]) getSortedOverriddenKeysLocked() []*KeyState[TReference, TMetadata] {
	return sortedKeyStates(rc.overriddenKeys)
}

// deepLookingUpValueState is the value state of a key for which deep
// entries are being looked up.
type deepLookingUpValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]

	// Index of the stop set whose deep entry is being looked up.
	stopSetIndex int
	// If set, the keys in the cut for the current stop set,
	// sorted by key reference.
	cut []*KeyState[TReference, TMetadata]
	// Whether the lookup has started, meaning that it has been
	// decided whether the key is delegated.
	started bool
	// PROTOTYPE: whether the key is a unit of fan-out that is
	// evaluated by another builder. If none of its deep entries
	// yield a hit, it waits instead of being evaluated.
	delegated bool
	// Whether the list of keys in the cut for the current stop set
	// was served by a tag resolver that caches results, meaning
	// that it may be outdated.
	cutFromTagCache bool
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	stopSets := rc.getDeepStopSets(ks)
	stopSetIndex, cut, cutFromTagCache := vs.stopSetIndex, vs.cut, vs.cutFromTagCache
	keyLabel := rc.getMetricsKeyLabel(ks)

	// Lists of keys in cuts are rewritten when the cut of a key
	// changes, so a list served from a tag cache may be outdated.
	// If a deep entry cannot be used with such a list, the list is
	// read once more from storage (see retryWithoutTagCache).
	bypassTagCacheAt := -1
	var cachedCutListReference model_core.Decodable[TReference]
	retryWithoutTagCache := func() bool {
		if !cutFromTagCache || bypassTagCacheAt == stopSetIndex {
			return false
		}
		rc.lock.RLock()
		cachedCutListReference = ks.cutsRead[stopSets[stopSetIndex]].reference
		rc.lock.RUnlock()
		bypassTagCacheAt = stopSetIndex
		// Compensate for the increment of the loop.
		stopSetIndex--
		frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSets[stopSetIndex+1].name, "RetryWithoutTagCache").Inc()
		return true
	}

	// PROTOTYPE: units of fan-out that the router delegates are
	// looked up through the deep entries of their tier, like any
	// other key. Whether a key is delegated is decided once, when
	// its lookup starts.
	delegated := vs.delegated
	if !vs.started {
		delegated = rc.shouldDelegate(ks)
	}

	for ; stopSetIndex < len(stopSets); stopSetIndex, cut, cutFromTagCache = stopSetIndex+1, nil, false {
		stopSet := stopSets[stopSetIndex]
		if cut == nil {
			if stopSet.isEmpty() {
				rc.lock.RLock()
				cut = rc.getSortedOverriddenKeysLocked()
				rc.lock.RUnlock()
			} else {
				// Obtain the keys that were part of the
				// cut the last time a deep entry was
				// written.
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				bypassTagCache := bypassTagCacheAt == stopSetIndex
				cutLookupResult, cutListReference, found, servedFromTagCache, err := rc.readLookupResultWithCacheControl(
					ctx,
					cutTagKeyHash,
					tag.CacheControl{Bypass: bypassTagCache, NoStore: bypassTagCache},
				)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !found {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					continue
				}
				if bypassTagCache && cutListReference.Value.GetLocalReference() == cachedCutListReference.Value.GetLocalReference() {
					// The list served from the cache
					// was up to date, so the miss
					// stands.
					continue
				}
				cutFromTagCache = servedFromTagCache

				// Record that a list was read, even if it
				// turns out to be unusable, so that it is
				// resolved against storage before it is
				// replaced.
				rc.lock.Lock()
				if ks.cutsRead == nil {
					ks.cutsRead = map[*StopSet]cutRead[TReference, TMetadata]{}
				}
				ks.cutsRead[stopSet] = cutRead[TReference, TMetadata]{
					reference: cutListReference,
				}
				rc.lock.Unlock()

				cutKeys := cutLookupResult.Message.GetDeepCutKeys()
				if !cutKeys.IsSet() {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					retryWithoutTagCache()
					continue
				}
				var ok bool
				cut, ok, err = rc.resolveCachedKeys(ctx, model_core.Nested(cutLookupResult, cutKeys.GetElements()))
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !ok || len(cut) == 0 {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					cut = nil
					retryWithoutTagCache()
					continue
				}
				rc.lock.Lock()
				ks.cutsRead[stopSet] = cutRead[TReference, TMetadata]{
					cut:       cut,
					reference: cutListReference,
				}
				rc.lock.Unlock()
			}
		}

		// Wait for all keys in the cut to be evaluated, and
		// compute the hash of their keys and values.
		var unevaluatedDependencies []*KeyState[TReference, TMetadata]
		usable := true
		var dependenciesHash []byte
		rc.lock.RLock()
		for _, ksDep := range cut {
			if ksDep == ks {
				usable = false
				break
			}
			if vsDep := ksDep.valueState; !vsDep.isEvaluated() {
				unevaluatedDependencies = append(unevaluatedDependencies, ksDep)
			} else if vsDep.getError() != nil || !vsDep.isVariableDependency() {
				usable = false
				break
			}
		}
		if usable && len(unevaluatedDependencies) == 0 {
			h := computeDependenciesHash(cut)
			dependenciesHash = h[:]
		}
		rc.lock.RUnlock()
		if !usable {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Unusable").Inc()
			retryWithoutTagCache()
			continue
		}
		if len(unevaluatedDependencies) > 0 {
			return &deepLookingUpValueState[TReference, TMetadata]{
				stopSetIndex:    stopSetIndex,
				cut:             cut,
				started:         true,
				delegated:       delegated,
				cutFromTagCache: cutFromTagCache,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		// Deep entries are keyed by the values of the keys in
		// the cut, so an entry served from a tag cache is never
		// outdated.
		lookupResult, deepEntryReference, found, err := rc.readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if !found {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			retryWithoutTagCache()
			continue
		}
		hitDeep := lookupResult.Message.GetHitDeep()
		if !hitDeep.IsSet() {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResultReference, err := model_core.FlattenDecodableReference(model_core.Nested(lookupResult, hitDeep.GetGraphletLookupResultReference()))
		if err != nil {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		graphletLookupResult, err := rc.lookupResultReader.ReadObject(ctx, graphletLookupResultReference)
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		if graphletLookupResult.Message.WhichResult() != model_evaluation_cache_pb.LookupResult_HitGraphlet_case {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		evaluation, err := GraphletGetEvaluation(ctx, rc.graphletReader, model_core.Nested(graphletLookupResult, graphletLookupResult.Message.GetHitGraphlet()))
		if err != nil {
			if ctx.Err() != nil {
				return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
			}
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		value, err := model_core.FlattenOpaque(model_core.Nested(evaluation, evaluation.Message.GetValue()))
		if err != nil {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
			continue
		}
		frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Hit").Inc()

		// Remember the entry, so that deep entries of parents
		// can refer to it, and continue their walks from its
		// cut (fanout-design-review.md, D6).
		rc.lock.Lock()
		var cutListReference *model_core.Decodable[TReference]
		if cr, ok := ks.cutsRead[stopSet]; ok && !stopSet.isEmpty() {
			cutListReference = &cr.reference
		}
		ks.setDeepEntry(stopSet, cut, deepEntryReference, cutListReference)
		rc.lock.Unlock()

		// The keys between this key and the cut are not
		// evaluated. The cut takes the place of the hoisted
		// dependencies. As keys having deep entries are never
		// nested, there is no need to compute settled
		// dependencies.
		return &variableDependenciesUploadedValueState[TReference, TMetadata]{
			variableDependencyValueState:     rc.newVariableDependencyValueState(ks.keyReference, value),
			hitGraphletLookupResultReference: graphletLookupResultReference,
			hoistedVariableDependencies:      cut,
			deepStopSet:                      stopSet,
		}, nil
	}

	if delegated {
		// PROTOTYPE: no deep entry yielded a hit, and the key
		// is evaluated by another builder. Keys without variable
		// dependencies have no deep entries, but their value is
		// stored in the initial lookup result. Otherwise, the key
		// waits. It is neither looked up any further nor
		// evaluated, as either would duplicate the work of the
		// other builder.
		rootTagKeyHash, err := rc.getCacheLookupTagKeyHash(ks, nil)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		rootLookupResult, rootLookupResultReference, found, err := rc.readLookupResult(ctx, rootTagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if found && rootLookupResult.Message.WhichResult() == model_evaluation_cache_pb.LookupResult_HitValue_case {
			return &noDependenciesUploadedValueState[TReference, TMetadata]{
				hitValueLookupResultReference: rootLookupResultReference,
			}, nil
		}
		return &waitingValueState[TReference, TMetadata]{}, nil
	}

	// No deep entry yielded a hit. Fall back to the initial lookup.
	return evaluateInitialLookup(ctx, rc, ks /* bypassTagCache = */, false)
}

func (deepLookingUpValueState[TReference, TMetadata]) isCacheLookup() bool {
	return true
}

func (deepLookingUpValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return &computingValueState[TReference, TMetadata]{}
}

func (deepLookingUpValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	return &evaluationFailedValueState[TReference, TMetadata]{
		err: err,
	}
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (deepLookingUpValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (deepLookingUpValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// maximumCoveredDeepEntryHeight is the largest height of a deep entry
// that the deep entries of parents refer to (fanout-design-review.md,
// D6). A deep entry refers to the deep entries of units below it, which
// refer to entries further below. Without a bound, the height of
// entries would grow with the depth of the graph, until it exceeds what
// the object store accepts. Entries taller than this are not referred
// to, meaning that a hit on a parent does not keep them alive.
//
// As this shapes the objects that are stored, it is global, and the
// decision to refer to an entry only depends on the height of that
// entry, which is a function of its contents.
const maximumCoveredDeepEntryHeight = 192

// coverDeepEntriesOfUnits controls whether deep entries refer to the
// deep entries of units below them (fanout-design-review.md, D6, item
// 4). It is only disabled by tests, as a negative control.
var coverDeepEntriesOfUnits = true

// deepEntry describes a deep entry of a key that was either written or
// obtained through a hit during this build.
type deepEntry[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// The keys in the cut, sorted by key reference.
	cut []*KeyState[TReference, TMetadata]
	// The LookupResult of the deep entry.
	reference model_core.Decodable[TReference]
	// The LookupResult containing the list of keys in the cut, if
	// known. Entries for the empty stop set don't have one.
	cutListReference *model_core.Decodable[TReference]
}

// cutRead contains the list of keys in the cut of a key that was read
// from storage while looking up a deep entry, and the LookupResult that
// contained it.
type cutRead[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	cut       []*KeyState[TReference, TMetadata]
	reference model_core.Decodable[TReference]
}

// setDeepEntry records that a key has a deep entry for a given stop
// set. This method must be called with the RecursiveComputer's lock
// held.
func (fks *frontierKeyState[TReference, TMetadata]) setDeepEntry(stopSet *StopSet, cut []*KeyState[TReference, TMetadata], reference model_core.Decodable[TReference], cutListReference *model_core.Decodable[TReference]) {
	if fks.deepEntries == nil {
		fks.deepEntries = map[*StopSet]deepEntry[TReference, TMetadata]{}
	}
	fks.deepEntries[stopSet] = deepEntry[TReference, TMetadata]{
		cut:              cut,
		reference:        reference,
		cutListReference: cutListReference,
	}
}

// cutOutcome is the outcome of computeCutLocked().
type cutOutcome int

const (
	// cutComputed indicates that the cut was computed.
	cutComputed cutOutcome = iota
	// cutUnavailable indicates that the cut cannot be computed.
	cutUnavailable
	// cutPending indicates that the cut cannot be computed yet,
	// as the deep entries of some of the units between the key
	// and its cut have not been written yet.
	cutPending
)

// computeCutLocked computes the cut of a key for a given stop set: the
// nearest keys below it that are overridden or at which the walk stops
// (see Frontier.stopsAt()). It also returns the references of the deep
// entries that a deep entry of the key for the stop set refers to, so
// that they remain alive while hits on the entry skip them
// (fanout-design-review.md, D6, item 4), and the number of entries that
// are not referred to, because they are too tall.
//
// The walk starts at the provided keys: the cut of the key's next finer
// deep entry, if any, or its hoisted dependencies otherwise. Where it
// meets a unit having deep entries, it refers to that unit's coarsest
// deep entry whose stop set contains the given one. If that entry's
// stop set is equal to the given one, the walk stops at the unit, and
// the entry's cut becomes part of the cut. Otherwise, it continues from
// the entry's cut. The keys below a unit are thus never visited, and
// the walk does not depend on whether the unit was evaluated or
// obtained through a deep entry. As the stop sets of the tiers of
// units that the walk passes contain the given one, this yields the
// same cut as walking through every key.
//
// The cut cannot be computed if some of the keys below the key failed,
// or if a unit has no deep entry for a stop set containing the given
// one. If a unit has not completed writing its deep entries,
// cutPending is returned.
//
// This method must be called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCutLocked(ks *KeyState[TReference, TMetadata], stopSet *StopSet, start []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], []model_core.Decodable[TReference], int, cutOutcome) {
	cut := map[*KeyState[TReference, TMetadata]]struct{}{}
	visited := map[*KeyState[TReference, TMetadata]]struct{}{ks: {}}
	var covered []model_core.Decodable[TReference]
	uncovered := 0
	pending := slices.Clone(start)
	for len(pending) > 0 {
		ksDep := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, ok := visited[ksDep]; ok {
			continue
		}
		visited[ksDep] = struct{}{}
		if ksDep.valueState.isOverridden() || rc.frontier.stopsAt(stopSet, ksDep.tier) {
			cut[ksDep] = struct{}{}
			continue
		}
		vsDep := ksDep.valueState
		if !vsDep.isEvaluated() || vsDep.getError() != nil {
			return nil, nil, 0, cutUnavailable
		}

		tierStopSets := rc.getDeepStopSets(ksDep)
		if len(tierStopSets) == 0 {
			// Not a unit having deep entries. Continue the
			// walk below it.
			pending = append(pending, vsDep.getHoistedDependencies()...)
			continue
		}

		// A unit between the key and its cut. Its deep entries
		// are written before its upload completes.
		if ksDep.keyStateEvaluation != nil {
			return nil, nil, 0, cutPending
		}
		var entryStopSet *StopSet
		for _, candidate := range tierStopSets {
			if stopSet.isSubsetOf(candidate) {
				entryStopSet = candidate
				break
			}
		}
		entry, ok := ksDep.deepEntries[entryStopSet]
		if entryStopSet == nil || !ok {
			return nil, nil, 0, cutUnavailable
		}
		if entry.reference.Value.GetHeight() > maximumCoveredDeepEntryHeight {
			uncovered++
		} else if coverDeepEntriesOfUnits {
			covered = append(covered, entry.reference)
		}
		if entryStopSet == stopSet {
			// The entry's cut is part of the cut.
			for _, ksCut := range entry.cut {
				cut[ksCut] = struct{}{}
			}
		} else {
			// The entry's cut is above the cut. Continue the
			// walk from it.
			pending = append(pending, entry.cut...)
		}
	}
	return sortedKeyStates(cut), covered, uncovered, cutComputed
}

// computeCut calls computeCutLocked(), waiting for units between the
// key and its cut to write their deep entries. Keys are uploaded in the
// order in which they were evaluated, and keys below a key are
// evaluated before it, so this does not deadlock.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCut(ctx context.Context, ks *KeyState[TReference, TMetadata], stopSet *StopSet, start []*KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], []model_core.Decodable[TReference], int, cutOutcome, error) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	for {
		cut, covered, uncovered, outcome := rc.computeCutLocked(ks, stopSet, start)
		if outcome != cutPending {
			return cut, covered, uncovered, outcome, nil
		}
		if err := rc.completedKeysWait.Wait(ctx, &rc.lock); err != nil {
			// Wait() returns without the lock held if the
			// context is done.
			rc.lock.Lock()
			return nil, nil, 0, cutUnavailable, err
		}
	}
}

// uploadDeepEntries stores deep entries of a key that has been
// evaluated and uploaded. Entries are written for every stop set,
// except the one through which the value was obtained, and finer ones,
// as the keys between those cuts were not evaluated.
//
// Entries are written from fine to coarse, so that each entry can
// refer to the next finer one, and start its walk at that entry's cut.
// Besides the key's graphlet, each entry refers to its list of keys in
// the cut, its next finer entry, and the deep entries of the units
// between the key and its cut (fanout-design-review.md, D6). These are
// all functions of the values of the keys in the cut, so that what is
// stored does not depend on which entries yielded hits.
func (rc *RecursiveComputer[TReference, TMetadata]) uploadDeepEntries(ctx context.Context, ks *KeyState[TReference, TMetadata], vs valueState[TReference, TMetadata]) error {
	stopSets := rc.getDeepStopSets(ks)
	if len(stopSets) == 0 {
		return nil
	}
	uvs, ok := vs.(*variableDependenciesUploadedValueState[TReference, TMetadata])
	if !ok {
		// Keys without variable dependencies, or that failed.
		return nil
	}
	var finerEntry *deepEntry[TReference, TMetadata]
	if uvs.deepStopSet != nil {
		rc.lock.RLock()
		if entry, ok := ks.deepEntries[uvs.deepStopSet]; ok {
			finerEntry = &entry
		}
		rc.lock.RUnlock()
		stopSets = stopSets[:slices.Index(stopSets, uvs.deepStopSet)]
	}

	keyLabel := rc.getMetricsKeyLabel(ks)
	for i := len(stopSets) - 1; i >= 0; i-- {
		stopSet := stopSets[i]

		// Compute the cut, and the deep entries of units
		// between the key and its cut to refer to.
		start := uvs.hoistedVariableDependencies
		if finerEntry != nil {
			start = finerEntry.cut
		}
		cut, covered, uncovered, outcome, err := rc.computeCut(ctx, ks, stopSet, start)
		if err != nil {
			return err
		}
		rc.lock.RLock()
		ok := outcome == cutComputed
		if stopSet.isEmpty() {
			// The cut of the empty stop set consists of all
			// overridden keys, so that it can be looked up
			// without a list of keys. The walk above only
			// gathers the deep entries to refer to.
			cut = rc.getSortedOverriddenKeysLocked()
		}
		var dependenciesHash [32]byte
		if ok {
			for _, ksDep := range cut {
				if vsDep := ksDep.valueState; !vsDep.isEvaluated() || vsDep.getError() != nil || !vsDep.isVariableDependency() || (!stopSet.isEmpty() && !ksDep.keyMessage.isSet()) {
					ok = false
					break
				}
			}
			ok = ok && len(cut) > 0
		}
		if ok {
			dependenciesHash = computeDependenciesHash(cut)
		}
		var existingCut cutRead[TReference, TMetadata]
		hasCutRead := false
		if ks.keyStateEvaluation != nil {
			existingCut, hasCutRead = ks.cutsRead[stopSet]
		}
		rc.lock.RUnlock()
		if !ok {
			frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "CutUnavailable").Inc()
			finerEntry = nil
			continue
		}

		var cutListReference *model_core.Decodable[TReference]
		if !stopSet.isEmpty() {
			// Store the list of keys in the cut, unless
			// the list that was read is identical.
			if hasCutRead && slices.Equal(cut, existingCut.cut) {
				cutListReference = &existingCut.reference
			} else {
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return err
				}
				if hasCutRead {
					// The list that was read may have
					// been served from a tag cache.
					// Resolve the tag against storage,
					// so that the cache does not retain
					// the list that is about to be
					// replaced, and so that a list that
					// is already up to date is not
					// written again.
					storedCutList, storedCutListReference, found, err := rc.readLookupResultForUpdate(ctx, cutTagKeyHash)
					if err != nil {
						return err
					}
					if found {
						if cutKeys := storedCutList.Message.GetDeepCutKeys(); cutKeys.IsSet() {
							storedKeyReferences, ok, err := rc.getCachedKeyReferences(ctx, model_core.Nested(storedCutList, cutKeys.GetElements()))
							if err != nil {
								return err
							}
							if ok && len(storedKeyReferences) == len(cut) && !slices.ContainsFunc(cut, func(ksCut *KeyState[TReference, TMetadata]) bool {
								_, ok := storedKeyReferences[ksCut.keyReference]
								return !ok
							}) {
								cutListReference = &storedCutListReference
							}
						}
					}
				}
			}
			if cutListReference == nil {
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return err
				}
				keys, err := rc.getKeysForSortedList(ctx, cut)
				if err != nil {
					return err
				}
				storedCutListReference, err := rc.storeLookupResult(
					ctx,
					cutTagKeyHash,
					model_core.NewPatchedMessage(
						(&model_evaluation_cache_pb.LookupResultBuilder{}).
							SetDeepCutKeys(
								(&list_pb.ListBuilder[model_evaluation_pb.KeysView]{}).
									SetElements(btree.BuildAll(keys.Message)).
									Build(),
							),
						keys.Patcher,
					),
				)
				if err != nil {
					return err
				}
				decodableCutListReference := model_core.CopyDecodable(cutTagKeyHash, storedCutListReference)
				cutListReference = &decodableCutListReference
				frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Cut").Inc()
			}
		}

		// Store the deep entry itself, referring to the lookup
		// result containing the key's graphlet, its list of
		// keys in the cut, its next finer entry, and the deep
		// entries of units between the key and its cut.
		var coveredDeepEntries model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata]
		if len(covered) > 0 {
			coveredDeepEntries, err = rc.buildLookupResultReferences(ctx, covered)
			if err != nil {
				return err
			}
		}
		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash[:])
		if err != nil {
			return err
		}
		addReference := func(patcher *model_core.ReferencePatcher[TMetadata], reference model_core.Decodable[TReference]) protorecord.Built[model_core_pb.DecodableReferenceView] {
			return patcher.AddDecodableReference(
				model_core.CopyDecodable(
					reference,
					model_core.CaptureExistingObject(rc.objectManager, reference.Value),
				),
			).Build()
		}
		lookupResultReference, err := rc.storeLookupResult(
			ctx,
			tagKeyHash,
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				hitDeep := (&model_evaluation_cache_pb.LookupResult_HitDeepBuilder{}).
					SetGraphletLookupResultReference(addReference(patcher, uvs.hitGraphletLookupResultReference))
				if cutListReference != nil {
					hitDeep.SetCutKeysLookupResultReference(addReference(patcher, *cutListReference))
				}
				if finerEntry != nil {
					hitDeep.SetFinerDeepEntryReference(addReference(patcher, finerEntry.reference))
				}
				if len(coveredDeepEntries.Message) > 0 {
					hitDeep.SetCoveredDeepEntries(
						(&list_pb.ListBuilder[model_core_btree_pb.NodeView[model_core_pb.DecodableReferenceView, wellknown.EmptyView]]{}).
							SetElements(btree.BuildAll(coveredDeepEntries.Message)).
							Build(),
					)
					patcher.Merge(coveredDeepEntries.Patcher)
				}
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).SetHitDeep(hitDeep.Build())
			}),
		)
		if err != nil {
			return err
		}
		height := lookupResultReference.GetHeight()
		frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Entry").Inc()
		if uncovered > 0 {
			frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Uncovered").Add(float64(uncovered))
		}
		frontierDeepEntryHeight.WithLabelValues(keyLabel, stopSet.name).Observe(float64(height))

		// Remember the entry, so that the cuts and deep entries
		// of parents can continue from it and refer to it.
		entry := deepEntry[TReference, TMetadata]{
			cut:              cut,
			reference:        model_core.CopyDecodable(tagKeyHash, lookupResultReference),
			cutListReference: cutListReference,
		}
		rc.lock.Lock()
		ks.setDeepEntry(stopSet, entry.cut, entry.reference, entry.cutListReference)
		rc.uncoveredDeepEntryReferences += uint64(uncovered)
		rc.maximumDeepEntryHeight = max(rc.maximumDeepEntryHeight, height)
		rc.lock.Unlock()
		finerEntry = &entry
	}
	return nil
}

// buildLookupResultReferences builds a B-tree containing a sorted list
// of references to LookupResult messages, without duplicates.
func (rc *RecursiveComputer[TReference, TMetadata]) buildLookupResultReferences(ctx context.Context, references []model_core.Decodable[TReference]) (model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata], error) {
	slices.SortFunc(references, func(a, b model_core.Decodable[TReference]) int {
		return bytes.Compare(a.Value.GetLocalReference().GetRawReference(), b.Value.GetLocalReference().GetRawReference())
	})
	references = slices.CompactFunc(references, func(a, b model_core.Decodable[TReference]) bool {
		return a.Value.GetLocalReference() == b.Value.GetLocalReference()
	})

	builder := btree.NewBuilder(
		ctx,
		rc.btreeOptions,
		btree.Summarizer[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_core_pb.DecodableReferenceView]{}),
	)
	defer builder.Discard()
	for _, reference := range references {
		if err := builder.PushChild(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}] {
			return btree.NewLeaf[model_core_pb.DecodableReferenceView, wellknown.EmptyView](
				patcher.AddDecodableReference(
					model_core.CopyDecodable(
						reference,
						model_core.CaptureExistingObject(rc.objectManager, reference.Value),
					),
				).Build(),
				struct{}{},
			)
		})); err != nil {
			return model_core.PatchedMessage[[]btree.Node[model_core_pb.DecodableReferenceView, wellknown.EmptyView, struct{}], TMetadata]{}, err
		}
	}
	return builder.FinalizeList()
}
