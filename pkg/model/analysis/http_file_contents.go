package analysis

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"

	"bonanza.build/pkg/crypto"
	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	model_executewithstorage "bonanza.build/pkg/model/executewithstorage"
	encryptedaction_pb "bonanza.build/pkg/proto/encryptedaction"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
	model_fetch_pb "bonanza.build/pkg/proto/model/fetch"

	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

var fetchActionObjectType = util.Must(protorecord.NewKey(model_fetch_pb.ActionView{}.Type()))

func (c *baseComputer[TReference, TMetadata]) ComputeHTTPFileContentsValue(ctx context.Context, key model_analysis_pb.HttpFileContents_KeyView, e HTTPFileContentsEnvironment[TReference, TMetadata]) (PatchedHTTPFileContentsValue[TMetadata], error) {
	fetchOptions := key.GetFetchOptions()
	if !fetchOptions.IsSet() {
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("no fetch options provided")
	}
	target := fetchOptions.GetTarget()
	if !target.IsSet() {
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("no target provided")
	}

	// Depend on whether the build may use credentials for each of
	// the hosts that are accessed. The result of a fetch that used
	// credentials is then only reused by builds that may use them
	// as well, and so are any results derived from it. Builds that
	// may not use them fetch the file again, without credentials.
	gotCredentialHostAccess := true
	useCredentials := false
	checkedHosts := map[string]struct{}{}
	for rawURL := range target.GetUrls().Values() {
		parsedURL, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		host := parsedURL.Hostname()
		if _, ok := checkedHosts[host]; ok || host == "" {
			continue
		}
		checkedHosts[host] = struct{}{}
		credentialHostAccess := e.GetCredentialHostAccessValue((&model_analysis_pb.CredentialHostAccess_KeyBuilder{}).SetHost(host))
		if !credentialHostAccess.IsSet() {
			gotCredentialHostAccess = false
		} else if credentialHostAccess.Message.GetAuthorized() {
			useCredentials = true
		}
	}

	actionEncodersValue := e.GetActionEncodersValue(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	actionEncoders, gotActionEncoders := e.GetActionEncodersObject(&model_analysis_pb.ActionEncoders_KeyBuilder{})
	fetchPlatform := e.GetRegisteredFetchPlatformValue(&model_analysis_pb.RegisteredFetchPlatform_KeyBuilder{})
	fileCreationParametersValue := e.GetFileCreationParametersValue(&model_analysis_pb.FileCreationParameters_KeyBuilder{})
	registeredFetchPlatformValue := e.GetRegisteredFetchPlatformValue(&model_analysis_pb.RegisteredFetchPlatform_KeyBuilder{})
	if !actionEncodersValue.IsSet() ||
		!gotActionEncoders ||
		!fetchPlatform.IsSet() ||
		!fileCreationParametersValue.IsSet() ||
		!registeredFetchPlatformValue.IsSet() ||
		!gotCredentialHostAccess {
		return PatchedHTTPFileContentsValue[TMetadata]{}, evaluation.ErrMissingDependency
	}

	fetchPlatformECDHPublicKey, err := crypto.ParsePKIXECDHPublicKey(registeredFetchPlatformValue.Message.GetFetchPlatformPkixPublicKey())
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, fmt.Errorf("invalid fetch platform PKIX public key: %w", err)
	}

	// Only send the grant of the build to the fetcher if it may
	// use credentials for any of the hosts.
	var credentialGrant []byte
	if useCredentials {
		credentialGrant = c.credentialGrant
	}

	createdAction, err := actionEncoders.Writers.FetchAction.EncodeObject(
		model_core.BuildPatched(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[TMetadata]) *model_fetch_pb.ActionBuilder {
			return (&model_fetch_pb.ActionBuilder{}).
				SetFileCreationParameters(model_core.Patch(e, model_core.Nested(fileCreationParametersValue, fileCreationParametersValue.Message.GetFileCreationParameters())).Merge(patcher)).
				SetTarget(protorecord.NewEmbedded(target, noReferences))
		})),
	)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, err
	}
	capturedAction, err := createdAction.Value.Capture(ctx, e)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, err
	}

	// Compute a stable fingerprint for this action. Assume that
	// only the URLs in the target to be fetched contribute to the
	// amount of time it takes to fulfil the request.
	stableFingerprint := sha256.Sum256(util.Must(protorecord.Marshal(model_core.NewTopLevelAny(
		model_fetch_pb.TargetView{}.Type(),
		(&model_fetch_pb.TargetBuilder{}).SetUrls(protorecord.NewEmbedded(target.GetUrls(), noReferences)),
	))))

	actionReference := model_core.CopyDecodable(
		createdAction,
		e.ReferenceObject(capturedAction),
	)
	action := &model_executewithstorage.Action[TReference]{
		Reference: &actionReference,
		Encoders:  actionEncodersValue.Message.GetActionEncoders(),
		Type:      fetchActionObjectType,

		CredentialGrant: credentialGrant,
	}
	actionAdditionalData := encryptedaction_pb.Action_AdditionalData_builder{
		StableFingerprint: stableFingerprint[:],
		ExecutionTimeout:  &durationpb.Duration{Seconds: 3600},
	}.Build()

	// Fetches only yield a deterministic result if an integrity is
	// provided, as the fetcher rejects files whose contents don't
	// match. Only such fetches may be answered from the action
	// cache. Failures are reported as part of the result, and are
	// not cached, as they may be transient.
	//
	// The same policy applies to commands, of which only results
	// with status OK and exit code zero are cached (see
	// ComputeRawActionResultValue()).
	var resultReference *model_core.Decodable[TReference]
	useActionCache := c.actionCache != nil && target.GetIntegrity().IsSet()
	if useActionCache {
		// The action cache is used on a best-effort basis.
		// Failures to look up or store results are logged, and
		// cause the fetch to be performed as if no cache was
		// used.
		cachedResultReference, found, err := c.actionCache.GetActionResult(ctx, fetchPlatformECDHPublicKey, action, actionAdditionalData)
		if err != nil {
			util.DefaultErrorLogger.Log(util.StatusWrap(err, "Failed to look up cached fetch result"))
		} else if found && cachedResultReference != nil {
			resultReference = cachedResultReference
			// The cached result is already stored.
			useActionCache = false
		}
	}
	if resultReference == nil {
		var err error
		resultReference, err = c.runFetch(ctx, fetchPlatformECDHPublicKey, action, actionAdditionalData, actionEncoders, e)
		if err != nil {
			return PatchedHTTPFileContentsValue[TMetadata]{}, err
		}
	}

	result, err := actionEncoders.Readers.FetchResult.ReadObject(ctx, *resultReference)
	if err != nil {
		return PatchedHTTPFileContentsValue[TMetadata]{}, fmt.Errorf("failed to read completion event: %w", err)
	}

	switch result.Message.WhichOutcome() {
	case model_fetch_pb.Result_Success_case:
		if useActionCache {
			if err := c.actionCache.UpdateActionResult(ctx, fetchPlatformECDHPublicKey, action, actionAdditionalData, resultReference); err != nil {
				util.DefaultErrorLogger.Log(util.StatusWrap(err, "Failed to store fetch result in cache"))
			}
		}
		success := model_core.Patch(e, model_core.Nested(result, result.Message.GetSuccess()))
		return model_core.NewPatchedMessage(
			(&model_analysis_pb.HttpFileContents_ValueBuilder{}).SetExists(success.Message),
			success.Patcher,
		), nil
	case model_fetch_pb.Result_Failure_case:
		err := status.ErrorProto(result.Message.GetFailure().ToProto())
		if fetchOptions.GetAllowFail() || status.Code(err) == codes.NotFound {
			return model_core.NewSimplePatchedMessage[TMetadata](
				&model_analysis_pb.HttpFileContents_ValueBuilder{},
			), nil
		}
		return PatchedHTTPFileContentsValue[TMetadata]{}, fmt.Errorf("failed to fetch file: %w", err)
	default:
		return PatchedHTTPFileContentsValue[TMetadata]{}, errors.New("unknown fetch result type")
	}
}

// runFetch runs a fetch action on a fetcher, reporting the number of
// bytes downloaded as progress. It returns a reference to the result.
func (c *baseComputer[TReference, TMetadata]) runFetch(
	ctx context.Context,
	fetchPlatformECDHPublicKey *ecdh.PublicKey,
	action *model_executewithstorage.Action[TReference],
	actionAdditionalData *encryptedaction_pb.Action_AdditionalData,
	actionEncoders *ActionEncoders[TReference, TMetadata],
	e HTTPFileContentsEnvironment[TReference, TMetadata],
) (*model_core.Decodable[TReference], error) {
	var resultReference *model_core.Decodable[TReference]
	var errExecution error
	for update := range c.executionClient.RunAction(
		ctx,
		fetchPlatformECDHPublicKey,
		action,
		actionAdditionalData,
		&resultReference,
		&errExecution,
	) {
		// Report the number of bytes downloaded by the fetcher.
		// The fetcher does not provide an event reference if
		// the event message is empty.
		if !update.HasEvent {
			continue
		}
		var event model_fetch_pb.EventView
		if update.Event != nil {
			m, err := actionEncoders.Readers.FetchEvent.ReadObject(ctx, *update.Event)
			if err != nil {
				return nil, fmt.Errorf("failed to read execution event: %w", err)
			}
			event = m.Message
		}
		e.ReportHTTPFileContentsProgress((&model_analysis_pb.HttpFileContents_ProgressBuilder{}).
			SetDownloaded((&model_evaluation_pb.ProgressCounterBuilder{}).
				SetCurrent(event.GetDownloadedSizeBytes()).
				SetTotal(event.GetTotalSizeBytes()).
				SetUnit(model_evaluation_pb.ProgressCounter_BYTES).Build()))
	}
	if errExecution != nil {
		return nil, errExecution
	}
	if resultReference == nil {
		return nil, errors.New("fetcher did not return a result")
	}
	return resultReference, nil
}
