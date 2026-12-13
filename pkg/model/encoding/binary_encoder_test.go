package encoding_test

import (
	"bytes"
	"testing"

	model_encoding "bonanza.build/pkg/model/encoding"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestBinaryEncoderFactory(t *testing.T) {
	zstdCompressing := model_encoding_pb.BinaryEncoder_builder{
		ZstdCompressing: &emptypb.Empty{},
	}.Build()
	minlzCompressing := model_encoding_pb.BinaryEncoder_builder{
		MinlzCompressing: &emptypb.Empty{},
	}.Build()
	encrypting := model_encoding_pb.BinaryEncoder_builder{
		Encrypting: model_encoding_pb.EncryptingBinaryEncoder_builder{
			EncryptionKey: bytes.Repeat([]byte{0x42}, 32),
		}.Build(),
	}.Build()
	errUnencrypted := status.Error(codes.InvalidArgument, "Binary encoders do not perform encryption, which is required by this server")

	for _, tc := range []struct {
		name           string
		configurations []*model_encoding_pb.BinaryEncoder
		isEncrypting   bool
	}{
		{name: "Empty", configurations: nil, isEncrypting: false},
		{name: "ZstdCompressing", configurations: []*model_encoding_pb.BinaryEncoder{zstdCompressing}, isEncrypting: false},
		{name: "MinlzCompressing", configurations: []*model_encoding_pb.BinaryEncoder{minlzCompressing}, isEncrypting: false},
		{name: "Encrypting", configurations: []*model_encoding_pb.BinaryEncoder{encrypting}, isEncrypting: true},
		// Compressing prior to encrypting is the typical setup.
		{name: "ZstdCompressingAndEncrypting", configurations: []*model_encoding_pb.BinaryEncoder{zstdCompressing, encrypting}, isEncrypting: true},
		{name: "MinlzCompressingAndEncrypting", configurations: []*model_encoding_pb.BinaryEncoder{minlzCompressing, encrypting}, isEncrypting: true},
		// Steps applied after encrypting only see ciphertext,
		// meaning the data that is stored remains encrypted.
		{name: "EncryptingAndZstdCompressing", configurations: []*model_encoding_pb.BinaryEncoder{encrypting, zstdCompressing}, isEncrypting: true},
		{name: "EncryptingAndMinlzCompressing", configurations: []*model_encoding_pb.BinaryEncoder{encrypting, minlzCompressing}, isEncrypting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("Strict", func(t *testing.T) {
				// The zero value of BinaryEncoderFactory
				// only accepts configurations that
				// perform encryption.
				var binaryEncoderFactory model_encoding.BinaryEncoderFactory

				_, err := binaryEncoderFactory.NewDeterministicBinaryEncoderFromProto(tc.configurations, 1<<20)
				if tc.isEncrypting {
					require.NoError(t, err)
				} else {
					testutil.RequireEqualStatus(t, errUnencrypted, err)
				}

				_, err = binaryEncoderFactory.NewKeyedBinaryEncoderFromProto(tc.configurations, 1<<20)
				if tc.isEncrypting {
					require.NoError(t, err)
				} else {
					testutil.RequireEqualStatus(t, errUnencrypted, err)
				}
			})

			t.Run("Permissive", func(t *testing.T) {
				binaryEncoderFactory := model_encoding.NewBinaryEncoderFactory(true)

				// Encryption authenticates the data,
				// meaning decoding fails if the
				// configuration is incorrect.
				deterministicBinaryEncoder, err := binaryEncoderFactory.NewDeterministicBinaryEncoderFromProto(tc.configurations, 1<<20)
				require.NoError(t, err)
				require.Equal(t, tc.isEncrypting, deterministicBinaryEncoder.IsAutoDetecting())

				keyedBinaryEncoder, err := binaryEncoderFactory.NewKeyedBinaryEncoderFromProto(tc.configurations, 1<<20)
				require.NoError(t, err)
				require.Equal(t, tc.isEncrypting, keyedBinaryEncoder.IsAutoDetecting())
			})
		})
	}

	t.Run("ExplicitlyStrict", func(t *testing.T) {
		// Passing false to NewBinaryEncoderFactory() should be
		// equivalent to using the zero value.
		_, err := model_encoding.NewBinaryEncoderFactory(false).NewDeterministicBinaryEncoderFromProto(
			[]*model_encoding_pb.BinaryEncoder{zstdCompressing},
			1<<20,
		)
		testutil.RequireEqualStatus(t, errUnencrypted, err)
	})

	t.Run("AuthenticatedAdditionalDataDistinguishesCodecs", func(t *testing.T) {
		// Because the encoder configuration preceding encryption
		// is hashed into the AEAD additional data, data encoded
		// with minlz_compressing + encrypting must fail decryption
		// when decoded with zstd_compressing + encrypting using
		// the same key, and vice versa.
		var factory model_encoding.BinaryEncoderFactory
		zstdDeterministic, err := factory.NewDeterministicBinaryEncoderFromProto(
			[]*model_encoding_pb.BinaryEncoder{zstdCompressing, encrypting},
			1<<20,
		)
		require.NoError(t, err)
		minlzDeterministic, err := factory.NewDeterministicBinaryEncoderFromProto(
			[]*model_encoding_pb.BinaryEncoder{minlzCompressing, encrypting},
			1<<20,
		)
		require.NoError(t, err)

		plaintext := bytes.Repeat([]byte("Bonanza MinLZ AAD isolation test. "), 64)
		minlzEncoded, minlzTag, err := minlzDeterministic.EncodeBinary(bytes.Clone(plaintext), 0)
		require.NoError(t, err)

		decoded, err := minlzDeterministic.DecodeBinary(minlzEncoded, minlzTag)
		require.NoError(t, err)
		require.Equal(t, plaintext, decoded)

		_, err = zstdDeterministic.DecodeBinary(minlzEncoded, minlzTag)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		zstdKeyed, err := factory.NewKeyedBinaryEncoderFromProto(
			[]*model_encoding_pb.BinaryEncoder{zstdCompressing, encrypting},
			1<<20,
		)
		require.NoError(t, err)
		minlzKeyed, err := factory.NewKeyedBinaryEncoderFromProto(
			[]*model_encoding_pb.BinaryEncoder{minlzCompressing, encrypting},
			1<<20,
		)
		require.NoError(t, err)

		nonce := bytes.Repeat([]byte{0x11}, minlzKeyed.GetDecodingParametersSizeBytes())
		minlzKeyedEncoded, err := minlzKeyed.EncodeBinary(bytes.Clone(plaintext), 0, nonce)
		require.NoError(t, err)

		decodedKeyed, err := minlzKeyed.DecodeBinary(minlzKeyedEncoded, nonce)
		require.NoError(t, err)
		require.Equal(t, plaintext, decodedKeyed)

		_, err = zstdKeyed.DecodeBinary(minlzKeyedEncoded, nonce)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}
