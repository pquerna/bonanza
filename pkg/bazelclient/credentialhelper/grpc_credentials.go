package credentialhelper

import (
	"context"
	"net/url"
	"strings"

	"google.golang.org/grpc/credentials"
)

type grpcCredentials struct {
	provider *Provider
	uri      *url.URL
}

// NewGRPCCredentials returns gRPC credentials that attach the headers
// obtained from the credential helper for a given endpoint URI to
// every call, like Bazel does for remote caching and execution.
func NewGRPCCredentials(provider *Provider, uri *url.URL) credentials.PerRPCCredentials {
	return &grpcCredentials{
		provider: provider,
		uri:      uri,
	}
}

func (c *grpcCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	headers, err := c.provider.GetHeaders(ctx, c.uri)
	if err != nil {
		return nil, err
	}
	metadata := make(map[string]string, len(headers))
	for name, values := range headers {
		metadata[strings.ToLower(name)] = strings.Join(values, ",")
	}
	return metadata, nil
}

// RequireTransportSecurity returns false, as Bazel also sends
// credentials obtained from helpers over connections without TLS. This
// permits the use of local UNIX sockets.
func (grpcCredentials) RequireTransportSecurity() bool {
	return false
}
