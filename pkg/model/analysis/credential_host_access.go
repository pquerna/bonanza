package analysis

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"slices"
	"time"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/evaluation"
	credentials_pb "bonanza.build/pkg/proto/credentials"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"google.golang.org/protobuf/proto"
)

func (c *baseComputer[TReference, TMetadata]) ComputeCredentialHostAccessValue(ctx context.Context, key model_analysis_pb.CredentialHostAccess_KeyView, e CredentialHostAccessEnvironment[TReference, TMetadata]) (PatchedCredentialHostAccessValue[TMetadata], error) {
	credentialAuthorization := e.GetCredentialAuthorizationValue(&model_analysis_pb.CredentialAuthorization_KeyBuilder{})
	if !credentialAuthorization.IsSet() {
		return PatchedCredentialHostAccessValue[TMetadata]{}, evaluation.ErrMissingDependency
	}
	authorizedHosts, err := verifyCredentialAuthorization(
		credentialAuthorization.Message.GetAuthorization(),
		credentialAuthorization.Message.GetSignature(),
		c.credentialAuthorizationPublicKeys,
		time.Now(),
	)
	if err != nil {
		return PatchedCredentialHostAccessValue[TMetadata]{}, err
	}
	_, authorized := slices.BinarySearch(authorizedHosts, key.GetHost())
	return model_core.NewSimplePatchedMessage[TMetadata](
		(&model_analysis_pb.CredentialHostAccess_ValueBuilder{}).SetAuthorized(authorized),
	), nil
}

// verifyCredentialAuthorization verifies the signature of a statement
// of the credential service that lists the hosts for which a build may
// obtain credentials, returning these hosts. An empty statement
// authorizes no hosts.
func verifyCredentialAuthorization(authorization, signature []byte, publicKeys []ed25519.PublicKey, now time.Time) ([]string, error) {
	if len(authorization) == 0 {
		return nil, nil
	}
	if !slices.ContainsFunc(publicKeys, func(publicKey ed25519.PublicKey) bool {
		return ed25519.Verify(publicKey, authorization, signature)
	}) {
		return nil, errors.New("credential authorization is not signed by any of the credential services that the builder trusts")
	}
	var message credentials_pb.Authorization
	if err := proto.Unmarshal(authorization, &message); err != nil {
		return nil, fmt.Errorf("invalid credential authorization: %w", err)
	}
	if expirationTime := message.GetExpirationTime().AsTime(); !now.Before(expirationTime) {
		return nil, fmt.Errorf("credential authorization expired at %s", expirationTime.Format(time.RFC3339))
	}
	hosts := message.GetHosts()
	if !slices.IsSorted(hosts) {
		return nil, errors.New("hosts in credential authorization are not sorted")
	}
	return hosts, nil
}
