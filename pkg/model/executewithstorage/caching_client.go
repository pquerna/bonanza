package executewithstorage

import (
	"context"
	"crypto/ecdh"
	"iter"

	model_core "bonanza.build/pkg/model/core"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	"bonanza.build/pkg/remoteexecution"

	"github.com/buildbarn/bb-storage/pkg/util"
)

// ActionCache stores results of actions that have been executed
// previously. It plays the same role as the ActionCache service of the
// Remote Execution API, with GetActionResult() and UpdateActionResult()
// corresponding to the RPCs of the same name.
//
// Implementations must only return a result for an action that is
// identical to the one for which the result was stored. This means
// that the cache key needs to cover everything that is sent to the
// worker: the platform, the action (including its encoders and type)
// and its execution timeout.
type ActionCache[TReference any] interface {
	GetActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	) (resultReference *model_core.Decodable[TReference], found bool, err error)
	UpdateActionResult(
		ctx context.Context,
		platformECDHPublicKey *ecdh.PublicKey,
		action *Action[TReference],
		actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
		resultReference *model_core.Decodable[TReference],
	) error
}

// ResultPreparer is called by the client returned by
// NewCachingClient() for every result of an action that was run, before
// the result is stored in the cache. The result that it returns is
// stored and returned to the caller in place of the original one.
//
// This can be used to remove fields from results that do not describe
// the outcome of the action, but differ between runs (e.g., the ID of
// the worker that ran the action, or its resource usage). This ensures
// that results obtained from the cache and results of actions that are
// run are identical.
//
// The ResultPreparer also decides whether the result may be stored in
// the cache at all, as only it is capable of interpreting the result.
// Results should only be stored if the action succeeded. Failures may
// be transient (e.g., timeouts on a busy worker, or the worker failing
// to download inputs), and storing them would cause every subsequent
// build to observe them.
type ResultPreparer[TReference any] func(ctx context.Context, resultReference *model_core.Decodable[TReference]) (preparedResultReference *model_core.Decodable[TReference], store bool, err error)

type cachingClient[TReference any] struct {
	base          remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]]
	cache         ActionCache[TReference]
	prepareResult ResultPreparer[TReference]
}

// NewCachingClient creates a decorator for the remote execution client
// that looks up results of actions in a cache before running them. If
// a result is present, the action is not run, and no execution events
// are yielded. Results of actions that are run to completion
// successfully are written to the cache.
//
// This decorator should only be used for actions whose results are
// fully determined by the action. Notably, it should not be used for
// actions that fetch data from external sources, as the cache would
// cause clients to observe stale data.
//
// If prepareResult is not nil, it is applied to results of actions
// that are run, and determines whether they are stored in the cache.
// If prepareResult is nil, all results of actions that are run to
// completion are stored.
func NewCachingClient[TReference any](
	base remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]],
	cache ActionCache[TReference],
	prepareResult ResultPreparer[TReference],
) remoteexecution.Client[*Action[TReference], *model_core.Decodable[TReference], *model_core.Decodable[TReference]] {
	return &cachingClient[TReference]{
		base:          base,
		cache:         cache,
		prepareResult: prepareResult,
	}
}

func (c *cachingClient[TReference]) RunAction(
	ctx context.Context,
	platformECDHPublicKey *ecdh.PublicKey,
	action *Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	resultReferenceOut **model_core.Decodable[TReference],
	errOut *error,
) iter.Seq[remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]] {
	noUpdates := func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]) bool) {}
	cachedResultReference, found, err := c.cache.GetActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData)
	if err != nil {
		*errOut = util.StatusWrap(err, "Failed to look up cached action result")
		return noUpdates
	}
	if found {
		*resultReferenceOut = cachedResultReference
		*errOut = nil
		return noUpdates
	}

	var baseResultReference *model_core.Decodable[TReference]
	var baseErr error
	updates := c.base.RunAction(
		ctx,
		platformECDHPublicKey,
		action,
		actionAdditionalData,
		&baseResultReference,
		&baseErr,
	)
	return func(yield func(remoteexecution.ExecutionUpdate[*model_core.Decodable[TReference]]) bool) {
		stopped := false
		for update := range updates {
			if !yield(update) {
				// The caller is no longer interested
				// in the outcome. Let the base client
				// finish, so that it reports the
				// cancelation.
				stopped = true
				break
			}
		}
		if baseErr != nil {
			*errOut = baseErr
			return
		}
		if stopped {
			// Don't store a result that may not have
			// been reported in full.
			*resultReferenceOut = baseResultReference
			*errOut = nil
			return
		}
		store := true
		if c.prepareResult != nil && baseResultReference != nil {
			preparedResultReference, prepareStore, err := c.prepareResult(ctx, baseResultReference)
			if err != nil {
				*errOut = util.StatusWrap(err, "Failed to prepare action result for storage in cache")
				return
			}
			baseResultReference = preparedResultReference
			store = prepareStore
		}
		if store {
			if err := c.cache.UpdateActionResult(ctx, platformECDHPublicKey, action, actionAdditionalData, baseResultReference); err != nil {
				*errOut = util.StatusWrap(err, "Failed to store action result in cache")
				return
			}
		}
		*resultReferenceOut = baseResultReference
		*errOut = nil
	}
}
