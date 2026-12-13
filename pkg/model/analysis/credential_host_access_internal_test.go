package analysis

import (
	"crypto/ed25519"
	"testing"
	"time"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/stretchr/testify/require"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestVerifyCredentialAuthorization(t *testing.T) {
	signingKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	otherKey := ed25519.NewKeyFromSeed(append(make([]byte, ed25519.SeedSize-1), 1))
	publicKeys := []ed25519.PublicKey{
		otherKey.Public().(ed25519.PublicKey),
		signingKey.Public().(ed25519.PublicKey),
	}
	now := time.Unix(1000, 0)
	newAuthorization := func(hosts []string, expirationTime time.Time) []byte {
		data, err := proto.Marshal(credentials_pb.Authorization_builder{
			Hosts:          hosts,
			ExpirationTime: timestamppb.New(expirationTime),
		}.Build())
		require.NoError(t, err)
		return data
	}

	t.Run("Empty", func(t *testing.T) {
		// Builds without a grant are authorized for no hosts.
		hosts, err := verifyCredentialAuthorization(nil, nil, publicKeys, now)
		require.NoError(t, err)
		require.Empty(t, hosts)
	})

	t.Run("Valid", func(t *testing.T) {
		authorization := newAuthorization([]string{"example.com", "github.com"}, now.Add(time.Hour))
		hosts, err := verifyCredentialAuthorization(authorization, ed25519.Sign(signingKey, authorization), publicKeys, now)
		require.NoError(t, err)
		require.Equal(t, []string{"example.com", "github.com"}, hosts)
	})

	t.Run("UntrustedSignature", func(t *testing.T) {
		authorization := newAuthorization([]string{"github.com"}, now.Add(time.Hour))
		_, err := verifyCredentialAuthorization(authorization, ed25519.Sign(signingKey, authorization), publicKeys[:1], now)
		require.EqualError(t, err, "credential authorization is not signed by any of the credential services that the builder trusts")
	})

	t.Run("Tampered", func(t *testing.T) {
		authorization := newAuthorization([]string{"github.com"}, now.Add(time.Hour))
		signature := ed25519.Sign(signingKey, authorization)
		tampered := newAuthorization([]string{"evil.example.com", "github.com"}, now.Add(time.Hour))
		_, err := verifyCredentialAuthorization(tampered, signature, publicKeys, now)
		require.EqualError(t, err, "credential authorization is not signed by any of the credential services that the builder trusts")
	})

	t.Run("Expired", func(t *testing.T) {
		authorization := newAuthorization([]string{"github.com"}, now)
		_, err := verifyCredentialAuthorization(authorization, ed25519.Sign(signingKey, authorization), publicKeys, now)
		require.ErrorContains(t, err, "credential authorization expired at ")
	})
}
