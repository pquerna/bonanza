package analysis

import (
	"context"

	model_core "bonanza.build/pkg/model/core"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

// ComputeCredentialAuthorizationValue is only called if the client did
// not provide the credential authorization of the build as an
// override, meaning that the build has no grant. It then has no
// authorization to obtain credentials for any host.
func (baseComputer[TReference, TMetadata]) ComputeCredentialAuthorizationValue(ctx context.Context, key model_analysis_pb.CredentialAuthorization_KeyView, e CredentialAuthorizationEnvironment[TReference, TMetadata]) (PatchedCredentialAuthorizationValue[TMetadata], error) {
	return model_core.NewSimplePatchedMessage[TMetadata](&model_analysis_pb.CredentialAuthorization_ValueBuilder{}), nil
}
