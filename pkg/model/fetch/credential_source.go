package fetch

import (
	"context"
	"net/http"
	"net/url"

	credentials_pb "bonanza.build/pkg/proto/credentials"
)

// CredentialSource provides the HTTP headers containing credentials
// that are needed to access a URL. Credentials are requested for every
// URL that is accessed, including mirrors and the targets of
// redirects, so that each host only receives its own credentials.
type CredentialSource interface {
	GetCredentials(ctx context.Context, url *url.URL) (http.Header, error)
}

type grpcCredentialSource struct {
	client credentials_pb.CredentialsClient
	grant  []byte
}

// NewGRPCCredentialSource creates a CredentialSource that obtains
// credentials from a credential service, on behalf of the build that
// was issued a given grant.
func NewGRPCCredentialSource(client credentials_pb.CredentialsClient, grant []byte) CredentialSource {
	return &grpcCredentialSource{
		client: client,
		grant:  grant,
	}
}

func (cs *grpcCredentialSource) GetCredentials(ctx context.Context, url *url.URL) (http.Header, error) {
	response, err := cs.client.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
		Grant: cs.grant,
		Uri:   url.String(),
	}.Build())
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	for _, header := range response.GetHeaders() {
		for _, value := range header.GetValues() {
			headers.Add(header.GetName(), value)
		}
	}
	return headers, nil
}
