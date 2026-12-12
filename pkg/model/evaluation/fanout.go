package evaluation

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"

	model_core "bonanza.build/pkg/model/core"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	"bonanza.build/pkg/storage/object"
)

// PROTOTYPE: fan-out of the evaluation of a build across builders
// (fanout-design.md §3.2 item 3, and §4, as amended by
// fanout-design-review.md).
//
// Keys in the frontier are units of fan-out. A RecursiveComputer may be
// given a FanOutRouter, which decides which units are evaluated
// elsewhere. Only units of tiers having deep entries are delegated.
// They are looked up through the deep entries of their tier, like any
// other key: the keys in the cut of each entry are evaluated (and may
// themselves be delegated), and the entry is resolved. If no entry
// yields a hit, the key is placed in the waiting state instead of being
// evaluated. Keys depending on it are blocked until the key is resumed
// or failed.
//
// When no key can make progress, and at least one key is waiting, the
// RecursiveComputer is stalled. WaitForEvaluation() then returns
// ErrStalled for keys that have not been evaluated. The cycle detector
// does not consider keys that are blocked on waiting keys to be part
// of a cycle.
//
// Nothing in this file affects what is stored: the router only
// decides which builder evaluates a unit.

// ErrStalled is returned by WaitForEvaluation() if a key cannot be
// evaluated, because evaluation depends on keys that are waiting to be
// evaluated by another builder.
var ErrStalled = errors.New("evaluation depends on keys that are evaluated by other builders")

// FanOutRouter decides whether units of fan-out that need to be
// evaluated are evaluated by this RecursiveComputer, or delegated.
type FanOutRouter interface {
	ShouldDelegate(keyReference object.LocalReference, keyTypeName string) bool
}

// SetFanOutRouter sets the router that decides which units of fan-out
// are evaluated elsewhere. The router may change its decisions over
// time (e.g., when escalating from collapsed mode). Whether a unit is
// delegated is decided once, when its lookup starts.
func (rc *RecursiveComputer[TReference, TMetadata]) SetFanOutRouter(router FanOutRouter) {
	rc.lock.Lock()
	rc.fanOutRouter = router
	rc.lock.Unlock()
}

// shouldDelegate returns whether a key that needs to be looked up is
// evaluated by another builder, meaning that it is placed in the
// waiting state if none of its deep entries yield a hit.
func (rc *RecursiveComputer[TReference, TMetadata]) shouldDelegate(ks *KeyState[TReference, TMetadata]) bool {
	rc.lock.RLock()
	router := rc.fanOutRouter
	eligible := router != nil &&
		rc.isDelegatableUnit(ks) &&
		ks.keyStateEvaluation != nil &&
		!ks.evaluateLocally
	rc.lock.RUnlock()
	if !eligible {
		return false
	}
	key, err := ks.keyMessage.get()
	if err != nil {
		return false
	}
	return router.ShouldDelegate(ks.keyReference, internKeyTypeName(key.Message.GetType()))
}

// isDelegatableUnit returns whether a key is a unit of fan-out that may
// be evaluated by another builder. Every key whose type is part of the
// frontier is a unit. Units may only be delegated if their tier has
// deep entries, as those are how the result of a unit evaluated
// elsewhere is found (fanout-design-review.md, D5). Units of tiers
// without deep entries, such as the source tier, are looked up, and
// evaluated on a miss, by whichever RecursiveComputer needs them.
func (rc *RecursiveComputer[TReference, TMetadata]) isDelegatableUnit(ks *KeyState[TReference, TMetadata]) bool {
	return ks.isNeverNested() && len(rc.getDeepStopSets(ks)) > 0
}

// EvaluateLocally marks a key as being evaluated by this
// RecursiveComputer, even if it is a unit of fan-out that the
// FanOutRouter would delegate. This is used for the keys that an action
// requests. It only affects scheduling, not what is stored.
func (rc *RecursiveComputer[TReference, TMetadata]) EvaluateLocally(ks *KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	if ks.keyStateEvaluation != nil {
		ks.evaluateLocally = true
	}
	rc.lock.Unlock()
}

// waitingValueState is the value state of a unit of fan-out that is
// evaluated by another builder. It is not queued for evaluation. Keys
// depending on it are blocked on it.
type waitingValueState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	unevaluatedValueState[TReference, TMetadata]
}

func (waitingValueState[TReference, TMetadata]) evaluate(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], []*KeyState[TReference, TMetadata]) {
	panic("waiting keys are not evaluated")
}

func (waitingValueState[TReference, TMetadata]) disableCacheLookup() valueState[TReference, TMetadata] {
	return nil
}

func (waitingValueState[TReference, TMetadata]) gotFailedDependency(err NestedError[TReference, TMetadata]) valueState[TReference, TMetadata] {
	panic("waiting keys are not blocked on other keys")
}

func (vs *waitingValueState[TReference, TMetadata]) getGraphlet(ctx context.Context, rc *RecursiveComputer[TReference, TMetadata], ks *KeyState[TReference, TMetadata]) (valueState[TReference, TMetadata], model_core.Message[model_evaluation_pb.GraphletView, TReference], error) {
	return vs, model_core.NewSimpleMessage[TReference](graphletView(&model_evaluation_pb.GraphletBuilder{})), nil
}

func (waitingValueState[TReference, TMetadata]) getHoistedDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

func (waitingValueState[TReference, TMetadata]) getSettledDependencies() []*KeyState[TReference, TMetadata] {
	return nil
}

// setStalledLocked marks the RecursiveComputer as stalled, waking up
// callers of WaitForEvaluation().
func (rc *RecursiveComputer[TReference, TMetadata]) setStalledLocked() {
	if !rc.stalled {
		rc.stalled = true
		if rc.stalledWait != nil {
			close(rc.stalledWait)
			rc.stalledWait = nil
		}
	}
}

// IsStalled returns whether no key can make progress, because
// evaluation depends on keys that are waiting.
func (rc *RecursiveComputer[TReference, TMetadata]) IsStalled() bool {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	return rc.stalled
}

// GetWaitingKeys returns the keys that are waiting to be evaluated by
// another builder, in the order in which they started waiting.
func (rc *RecursiveComputer[TReference, TMetadata]) GetWaitingKeys() []*KeyState[TReference, TMetadata] {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	keyStates := make([]*KeyState[TReference, TMetadata], 0, rc.waitingKeys.count)
	for ks := rc.waitingKeys.head.nextKey; ks != &rc.waitingKeys.head; ks = ks.nextKey {
		keyStates = append(keyStates, ks)
	}
	return keyStates
}

// ResumeWaitingKey causes a waiting key to be looked up again. This
// should be called after another builder has evaluated the key, so
// that a lookup of one of its deep entries yields a hit. The key is
// then looked up like any other key, and evaluated by this
// RecursiveComputer on a miss.
func (rc *RecursiveComputer[TReference, TMetadata]) ResumeWaitingKey(ks *KeyState[TReference, TMetadata]) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if _, ok := ks.valueState.(*waitingValueState[TReference, TMetadata]); !ok {
		return
	}
	rc.waitingKeys.remove(ks)
	ks.evaluateLocally = true
	ks.valueState = initialValueState[TReference, TMetadata]{}
	rc.enqueueForEvaluation(ks)
}

// FailWaitingKey marks a waiting key as failed. This should be called
// if another builder failed to evaluate the key.
func (rc *RecursiveComputer[TReference, TMetadata]) FailWaitingKey(ks *KeyState[TReference, TMetadata], err error) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if _, ok := ks.valueState.(*waitingValueState[TReference, TMetadata]); !ok {
		return
	}
	rc.waitingKeys.remove(ks)
	ks.valueState = &earlyFailedValueState[TReference, TMetadata]{err: err}
	rc.stalled = false
	rc.evaluatedKeyState(ks)
}

// StoredResult describes what was stored for a key: a fingerprint of
// its key and value, and the LookupResult containing its graphlet or
// value.
type StoredResult struct {
	// The reference of the key's DependenciesHashRecord, which is
	// derived from its key and value. Unset for keys whose values
	// are constant.
	ValueFingerprint object.LocalReference
	// The LookupResult containing the key's graphlet, or for keys
	// whose values are constant, its value.
	LookupResultReference object.LocalReference
	// Whether the value was computed by the RecursiveComputer, as
	// opposed to obtained from the cache. This is not part of what
	// is stored.
	Computed bool
	// The name of the key's type, if known. This is not part of
	// what is stored.
	KeyType string
}

// GetStoredResults returns what was stored for every key that has
// been evaluated and uploaded successfully. PROTOTYPE: this is used to
// check that builds whose evaluation is fanned out store the same
// results as builds evaluated by a single RecursiveComputer.
func (rc *RecursiveComputer[TReference, TMetadata]) GetStoredResults() map[object.LocalReference]StoredResult {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	results := map[object.LocalReference]StoredResult{}
	for keyReference, ks := range rc.keys {
		var result StoredResult
		switch vs := ks.valueState.(type) {
		case *variableDependenciesUploadedValueState[TReference, TMetadata]:
			result = StoredResult{
				ValueFingerprint:      vs.dependenciesHashRecordReference,
				LookupResultReference: vs.hitGraphletLookupResultReference.Value.GetLocalReference(),
				Computed:              vs.computed,
			}
		case *noDependenciesUploadedValueState[TReference, TMetadata]:
			result = StoredResult{
				LookupResultReference: vs.hitValueLookupResultReference.Value.GetLocalReference(),
				Computed:              vs.computed,
			}
		default:
			continue
		}
		if ks.keyMessage.isSet() {
			if key, err := ks.keyMessage.get(); err == nil {
				result.KeyType = internKeyTypeName(key.Message.GetType())
			}
		}
		results[keyReference] = result
	}
	return results
}

// WriteStoredResults writes what was stored for every key to a file,
// one key per line: the key reference, the value fingerprint (or "-"
// for keys whose values are constant), the reference of the
// LookupResult, and "computed" or "cached". PROTOTYPE: this is used to
// compare builds whose evaluation was fanned out across builders
// against builds evaluated by a single builder.
func (rc *RecursiveComputer[TReference, TMetadata]) WriteStoredResults(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for keyReference, result := range rc.GetStoredResults() {
		fingerprint := "-"
		if result.ValueFingerprint != (object.LocalReference{}) {
			fingerprint = result.ValueFingerprint.String()
		}
		origin := "cached"
		if result.Computed {
			origin = "computed"
		}
		keyType := result.KeyType
		if keyType == "" {
			keyType = "-"
		}
		fmt.Fprintf(w, "%s %s %s %s %s\n", keyReference, fingerprint, result.LookupResultReference, origin, keyType)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
