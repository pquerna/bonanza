package evaluation

import (
	"context"
	"slices"
	"sync"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	model_tag "bonanza.build/pkg/model/tag"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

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
			Help:      "Number of deep entries and lists of keys in cuts written, by kind of key, stop set and what was written.",
		},
		[]string{"key", "stop_set", "written"},
	)
)

func registerFrontierMetrics() {
	frontierPrometheusMetrics.Do(func() {
		prometheus.MustRegister(frontierDeepLookupsTotal)
		prometheus.MustRegister(frontierDeepEntriesWrittenTotal)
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
}

func (vs *deepLookingUpValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	stopSets := rc.getDeepStopSets(ks)
	stopSetIndex, cut := vs.stopSetIndex, vs.cut
	keyLabel := rc.getMetricsKeyLabel(ks)

	// PROTOTYPE: units of fan-out that the router delegates are
	// looked up through the deep entries of their tier, like any
	// other key. Whether a key is delegated is decided once, when
	// its lookup starts.
	delegated := vs.delegated
	if !vs.started {
		delegated = rc.shouldDelegate(ks)
	}

	for ; stopSetIndex < len(stopSets); stopSetIndex, cut = stopSetIndex+1, nil {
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
				cutLookupResult, _, found, err := rc.readLookupResult(ctx, cutTagKeyHash)
				if err != nil {
					return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
				}
				if !found {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
					continue
				}
				cutKeys := cutLookupResult.Message.GetDeepCutKeys()
				if !cutKeys.IsSet() {
					frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "NoCut").Inc()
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
					continue
				}
				rc.lock.Lock()
				if ks.cutsRead == nil {
					ks.cutsRead = map[*StopSet][]*KeyState[TReference, TMetadata]{}
				}
				ks.cutsRead[stopSet] = cut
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
			continue
		}
		if len(unevaluatedDependencies) > 0 {
			return &deepLookingUpValueState[TReference, TMetadata]{
				stopSetIndex: stopSetIndex,
				cut:          cut,
				started:      true,
				delegated:    delegated,
			}, unevaluatedDependencies
		}

		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		lookupResult, _, found, err := rc.readLookupResult(ctx, tagKeyHash)
		if err != nil {
			return &earlyFailedValueState[TReference, TMetadata]{err: err}, nil
		}
		if !found {
			frontierDeepLookupsTotal.WithLabelValues(keyLabel, stopSet.name, "Miss").Inc()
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
	return initialValueState[TReference, TMetadata]{}.evaluateInitialLookup(ctx, rc, ks)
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

// computeCutLocked computes the cut of an evaluated key for a given
// stop set: the nearest keys below it that are overridden or at which
// the walk stops (see Frontier.stopsAt()). False is returned if the cut
// cannot be computed, because some of the keys below the key have not
// been evaluated, or were obtained through a deep entry having a stop
// set that the given one is not a subset of. The latter cannot occur,
// as the walk stops at such keys, but is checked nonetheless.
//
// This method must be called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) computeCutLocked(ks *KeyState[TReference, TMetadata], stopSet *StopSet) ([]*KeyState[TReference, TMetadata], bool) {
	cut := map[*KeyState[TReference, TMetadata]]struct{}{}
	visited := map[*KeyState[TReference, TMetadata]]struct{}{ks: {}}
	expand := func(ksExpand *KeyState[TReference, TMetadata]) ([]*KeyState[TReference, TMetadata], bool) {
		vs := ksExpand.valueState
		if !vs.isEvaluated() || vs.getError() != nil {
			return nil, false
		}
		if uvs, ok := vs.(*variableDependenciesUploadedValueState[TReference, TMetadata]); ok && uvs.deepStopSet != nil && !stopSet.isSubsetOf(uvs.deepStopSet) {
			return nil, false
		}
		return vs.getHoistedDependencies(), true
	}
	pending, ok := expand(ks)
	if !ok {
		return nil, false
	}
	pending = slices.Clone(pending)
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
		if cached, ok := ksDep.cuts[stopSet]; ok {
			for _, ksCut := range cached {
				cut[ksCut] = struct{}{}
			}
			continue
		}
		hoisted, ok := expand(ksDep)
		if !ok {
			return nil, false
		}
		pending = append(pending, hoisted...)
	}
	return sortedKeyStates(cut), true
}

// uploadDeepEntries stores deep entries of a key that has been
// evaluated and uploaded. Entries are written for every stop set,
// except the one through which the value was obtained, and finer ones,
// as the keys between those cuts were not evaluated.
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
	if uvs.deepStopSet != nil {
		stopSets = stopSets[:slices.Index(stopSets, uvs.deepStopSet)]
	}

	keyLabel := rc.getMetricsKeyLabel(ks)
	for _, stopSet := range stopSets {
		rc.lock.RLock()
		var cut []*KeyState[TReference, TMetadata]
		ok := true
		if stopSet.isEmpty() {
			cut = rc.getSortedOverriddenKeysLocked()
		} else {
			cut, ok = rc.computeCutLocked(ks, stopSet)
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
		var cutRead []*KeyState[TReference, TMetadata]
		hasCutRead := false
		if ks.keyStateEvaluation != nil {
			cutRead, hasCutRead = ks.cutsRead[stopSet]
		}
		rc.lock.RUnlock()
		if !ok {
			frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "CutUnavailable").Inc()
			continue
		}

		if !stopSet.isEmpty() {
			// Cache the cut, so that cuts of parents can
			// be computed more efficiently.
			rc.lock.Lock()
			if ks.cuts == nil {
				ks.cuts = map[*StopSet][]*KeyState[TReference, TMetadata]{}
			}
			ks.cuts[stopSet] = cut
			rc.lock.Unlock()

			// Store the list of keys in the cut, unless
			// the list that was read is identical.
			if !hasCutRead || !slices.Equal(cut, cutRead) {
				cutTagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP_CUT, stopSet, nil)
				if err != nil {
					return err
				}
				keys, err := rc.getKeysForSortedList(ctx, cut)
				if err != nil {
					return err
				}
				if _, err := rc.storeLookupResult(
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
				); err != nil {
					return err
				}
				frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Cut").Inc()
			}
		}

		// Store the deep entry itself, referring to the lookup
		// result containing the key's graphlet.
		tagKeyHash, err := rc.getDeepTagKeyHash(ks, model_evaluation_cache_pb.LookupTagKeyData_SubsequentLookup_DEEP, stopSet, dependenciesHash[:])
		if err != nil {
			return err
		}
		if _, err := rc.storeLookupResult(
			ctx,
			tagKeyHash,
			model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_evaluation_cache_pb.LookupResultBuilder {
				return (&model_evaluation_cache_pb.LookupResultBuilder{}).
					SetHitDeep(
						(&model_evaluation_cache_pb.LookupResult_HitDeepBuilder{}).
							SetGraphletLookupResultReference(
								patcher.AddDecodableReference(
									model_core.CopyDecodable(
										uvs.hitGraphletLookupResultReference,
										model_core.CaptureExistingObject(rc.objectManager, uvs.hitGraphletLookupResultReference.Value),
									),
								).Build(),
							).
							Build(),
					)
			}),
		); err != nil {
			return err
		}
		frontierDeepEntriesWrittenTotal.WithLabelValues(keyLabel, stopSet.name, "Entry").Inc()
	}
	return nil
}
