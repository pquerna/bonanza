package credentials_test

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"testing"
	"time"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/auth"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// newMetadataAuthorizer creates an authorizer that permits requests
// whose private authentication metadata has a given value for "role".
func newMetadataAuthorizer(role string) auth.Authorizer {
	return authorizerFunc(func(ctx context.Context) bool {
		private, ok := auth.AuthenticationMetadataFromContext(ctx).GetRaw()["private"].(map[string]any)
		return ok && private["role"] == role
	})
}

type authorizerFunc func(ctx context.Context) bool

func (f authorizerFunc) Authorize(ctx context.Context, instanceNames []digest.InstanceName) []error {
	errs := make([]error, len(instanceNames))
	for i := range errs {
		if !f(ctx) {
			errs[i] = status.Error(codes.PermissionDenied, "Permission denied")
		}
	}
	return errs
}

func contextWithRole(t *testing.T, role string) context.Context {
	metadata, err := auth.NewAuthenticationMetadataFromRaw(map[string]any{
		"private": map[string]any{"role": role},
	})
	require.NoError(t, err)
	return auth.NewContextWithAuthenticationMetadata(context.Background(), metadata)
}

func headerValues(response *credentials_pb.GetCredentialsResponse) http.Header {
	headers := http.Header{}
	for _, header := range response.GetHeaders() {
		for _, value := range header.GetValues() {
			headers.Add(header.GetName(), value)
		}
	}
	return headers
}

func TestServer(t *testing.T) {
	ctrl := gomock.NewController(t)

	clock := NewMockClock(ctrl)
	signingKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	server := credentials.NewServer(
		clock,
		time.Hour,
		[]credentials.HostPolicy{
			{
				Hosts:            []string{"github.com", "*.internal.example.com"},
				BuildAuthorizer:  newMetadataAuthorizer("developer"),
				WorkerAuthorizer: newMetadataAuthorizer("fetcher"),
			},
		},
		map[string]http.Header{
			"artifacts.internal.example.com": {"Authorization": {"Bearer server-token"}},
			"unlisted.example.org":           {"Authorization": {"Bearer unlisted-token"}},
		},
		signingKey,
	)
	developerCtx := contextWithRole(t, "developer")
	fetcherCtx := contextWithRole(t, "fetcher")

	createGrantResponse := func(t *testing.T, ctx context.Context, lifetime time.Duration) *credentials_pb.CreateGrantResponse {
		clock.EXPECT().Now().Return(time.Unix(1000, 0))
		response, err := server.CreateGrant(ctx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{
					Host: "github.com",
					Headers: []*credentials_pb.Header{
						credentials_pb.Header_builder{
							Name:   "Authorization",
							Values: []string{"Basic client-token"},
						}.Build(),
					},
				}.Build(),
			},
			Lifetime: durationpb.New(lifetime),
		}.Build())
		require.NoError(t, err)
		require.Len(t, response.GetGrant(), 32)
		return response
	}
	createGrant := func(t *testing.T, ctx context.Context, lifetime time.Duration) []byte {
		return createGrantResponse(t, ctx, lifetime).GetGrant()
	}
	// requireAuthorization requires that a grant comes with a
	// signed statement listing the provided hosts.
	requireAuthorization := func(t *testing.T, response *credentials_pb.CreateGrantResponse, hosts []string) {
		t.Helper()
		require.True(t, ed25519.Verify(signingKey.Public().(ed25519.PublicKey), response.GetAuthorization(), response.GetAuthorizationSignature()))
		var authorization credentials_pb.Authorization
		require.NoError(t, proto.Unmarshal(response.GetAuthorization(), &authorization))
		require.Equal(t, hosts, authorization.GetHosts())
		require.True(t, response.GetExpirationTime().AsTime().Equal(authorization.GetExpirationTime().AsTime()))
	}
	getCredentials := func(ctx context.Context, grant []byte, uri string) (*credentials_pb.GetCredentialsResponse, error) {
		clock.EXPECT().Now().Return(time.Unix(1100, 0))
		return server.GetCredentials(ctx, credentials_pb.GetCredentialsRequest_builder{
			Grant: grant,
			Uri:   uri,
		}.Build())
	}

	t.Run("UnknownGrant", func(t *testing.T) {
		_, err := server.GetCredentials(fetcherCtx, credentials_pb.GetCredentialsRequest_builder{
			Grant: []byte("unknown"),
			Uri:   "https://github.com/acme/app.tar.gz",
		}.Build())
		require.Equal(t, status.Error(codes.Unauthenticated, "Grant is unknown or has expired"), err)
	})

	t.Run("ExpiredGrant", func(t *testing.T) {
		grant := createGrant(t, developerCtx, time.Minute)
		_, err := getCredentials(fetcherCtx, grant, "https://github.com/acme/app.tar.gz")
		require.Equal(t, status.Error(codes.Unauthenticated, "Grant is unknown or has expired"), err)
	})

	grant := createGrant(t, developerCtx, 24*time.Hour)

	t.Run("ClientCredentials", func(t *testing.T) {
		// Credentials provided by the client are handed to
		// workers that the policy permits. The lifetime of the
		// grant is capped to the maximum.
		response, err := getCredentials(fetcherCtx, grant, "https://github.com/acme/app.tar.gz")
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Basic client-token"}}, headerValues(response))
		require.True(t, time.Unix(1000, 0).Add(time.Hour).Equal(response.GetExpires().AsTime()))
	})

	t.Run("ServerCredentials", func(t *testing.T) {
		response, err := getCredentials(fetcherCtx, grant, "https://artifacts.internal.example.com/file")
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Bearer server-token"}}, headerValues(response))
	})

	t.Run("NoCredentialsNeeded", func(t *testing.T) {
		// Hosts for which no credentials exist can be accessed
		// without them, regardless of the policy.
		response, err := getCredentials(contextWithRole(t, "other"), grant, "https://mirror.bazel.build/file")
		require.NoError(t, err)
		require.Empty(t, response.GetHeaders())
	})

	t.Run("WorkerNotPermitted", func(t *testing.T) {
		_, err := getCredentials(contextWithRole(t, "builder"), grant, "https://github.com/acme/app.tar.gz")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Worker is not permitted to receive credentials for host \"github.com\"")
	})

	t.Run("BuildNotPermitted", func(t *testing.T) {
		otherGrant := createGrant(t, contextWithRole(t, "fork"), time.Hour)
		_, err := getCredentials(fetcherCtx, otherGrant, "https://artifacts.internal.example.com/file")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Contains(t, err.Error(), "Build is not permitted to obtain credentials for host \"artifacts.internal.example.com\"")
	})

	t.Run("NoPolicy", func(t *testing.T) {
		_, err := getCredentials(fetcherCtx, grant, "https://unlisted.example.org/file")
		require.Equal(t, status.Error(codes.PermissionDenied, "No policy permits handing out credentials for host \"unlisted.example.org\""), err)
	})

	t.Run("SubdomainPatternDoesNotMatchDomain", func(t *testing.T) {
		// "*.internal.example.com" only matches subdomains.
		// The server holds no credentials for the domain
		// itself, so none are needed.
		response, err := getCredentials(fetcherCtx, grant, "https://internal.example.com/file")
		require.NoError(t, err)
		require.Empty(t, response.GetHeaders())
	})

	t.Run("Authorization", func(t *testing.T) {
		// The statement lists the hosts for which credentials
		// exist, either provided by the client or held by the
		// server, that the policy lets the build obtain. Hosts
		// that no policy lists are left out.
		requireAuthorization(t, createGrantResponse(t, developerCtx, time.Hour), []string{
			"artifacts.internal.example.com",
			"github.com",
		})
		requireAuthorization(t, createGrantResponse(t, contextWithRole(t, "fork"), time.Hour), nil)
	})

	t.Run("InvalidHostName", func(t *testing.T) {
		_, err := server.CreateGrant(developerCtx, credentials_pb.CreateGrantRequest_builder{
			HostCredentials: []*credentials_pb.HostCredentials{
				credentials_pb.HostCredentials_builder{Host: "github.com/acme"}.Build(),
			},
		}.Build())
		require.Equal(t, status.Error(codes.InvalidArgument, "Invalid host name \"github.com/acme\""), err)
	})
}
