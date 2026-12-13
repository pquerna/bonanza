package tag_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"testing"
	"time"

	"bonanza.build/pkg/crypto"
	object_pb "bonanza.build/pkg/proto/storage/object"
	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type recordingUpdater struct {
	values []tag.SignedValue
}

func (u *recordingUpdater) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) error {
	u.values = append(u.values, value)
	return nil
}

func TestUpdaterServer(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keyHash := sha256.Sum256([]byte("key"))
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", 100, 0, 0, 0),
		Timestamp: time.Unix(1000, 0).UTC(),
	}
	signedValue, err := value.Sign(privateKey, keyHash)
	require.NoError(t, err)
	forgedValue := signedValue
	forgedValue.Signature[0] ^= 1

	newRequest := func(signedValue tag.SignedValue) *tag_pb.UpdateTagRequest {
		return tag_pb.UpdateTagRequest_builder{
			Namespace: object_pb.Namespace_builder{
				InstanceName:    "hello/world",
				ReferenceFormat: object_pb.ReferenceFormat_SHA256_V1,
			}.Build(),
			Key: tag_pb.Key_builder{
				SignaturePublicKey: crypto.MarshalPKIXEd25519PublicKey(publicKey),
				Hash:               keyHash[:],
			}.Build(),
			SignedValue: signedValue.ToProto(),
			LeaseValidationContext: object_pb.LeaseValidationContext_builder{
				Watermark: object_pb.Watermark_builder{
					ObtainedAt: timestamppb.Now(),
				}.Build(),
				IncarnationsHash:    []byte("hash"),
				ExpectedIncarnation: []byte("incarnation"),
			}.Build(),
		}.Build()
	}
	newServer := func(updater *recordingUpdater) tag_pb.UpdaterServer {
		return tag.NewUpdaterServer(
			updater,
			object.NewWatermark(clock.SystemClock, time.Minute, []byte("incarnation"), []byte("hash"), func() {}),
		)
	}

	t.Run("ValidSignature", func(t *testing.T) {
		updater := &recordingUpdater{}
		_, err := newServer(updater).UpdateTag(context.Background(), newRequest(signedValue))
		require.NoError(t, err)
		require.Equal(t, []tag.SignedValue{signedValue}, updater.values)
	})

	t.Run("InvalidSignature", func(t *testing.T) {
		// Values carrying an invalid signature must never be
		// stored. Storage shards may trust the records they
		// wrote, and there is no way to disable this check,
		// regardless of the value of BONANZA_PROTO_C3.
		for _, value := range []string{"", "boundary", "client-only"} {
			t.Setenv("BONANZA_PROTO_C3", value)
			updater := &recordingUpdater{}
			_, err := newServer(updater).UpdateTag(context.Background(), newRequest(forgedValue))
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid signed value: Invalid signature"), err)
			require.Empty(t, updater.values)
		}
	})

	t.Run("MalformedSignature", func(t *testing.T) {
		updater := &recordingUpdater{}
		request := newRequest(signedValue)
		request.GetSignedValue().SetSignature([]byte{1, 2, 3})
		_, err := newServer(updater).UpdateTag(context.Background(), request)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid signed value: Signature is 3 bytes in size, while 64 bytes were expected"), err)
		require.Empty(t, updater.values)
	})
}

func TestPrototypeVerificationMode(t *testing.T) {
	for _, tc := range []struct {
		value          string
		mode           tag.PrototypeVerificationMode
		shardRead      bool
		frontendVerify bool
	}{
		// Unset and unrecognized values must keep verifying
		// signatures everywhere. This includes "client-only",
		// which used to disable verification inside storage
		// shards.
		{"", tag.PrototypeVerificationModeAll, true, true},
		{"all", tag.PrototypeVerificationModeAll, true, true},
		{"Boundary", tag.PrototypeVerificationModeAll, true, true},
		{"client-only", tag.PrototypeVerificationModeAll, true, true},
		{"boundary", tag.PrototypeVerificationModeBoundary, false, false},
	} {
		mode := tag.ParsePrototypeVerificationMode(tc.value)
		require.Equal(t, tc.mode, mode, tc.value)
		require.Equal(t, tc.shardRead, mode.VerifySignaturesOnShardRead(), tc.value)
		require.Equal(t, tc.frontendVerify, mode.VerifySignaturesInFrontend(), tc.value)
	}

	t.Setenv("BONANZA_PROTO_C3", "")
	require.Equal(t, tag.PrototypeVerificationModeAll, tag.GetPrototypeVerificationMode())
	t.Setenv("BONANZA_PROTO_C3", "client-only")
	require.Equal(t, tag.PrototypeVerificationModeAll, tag.GetPrototypeVerificationMode())
	t.Setenv("BONANZA_PROTO_C3", "boundary")
	require.Equal(t, tag.PrototypeVerificationModeBoundary, tag.GetPrototypeVerificationMode())
}
