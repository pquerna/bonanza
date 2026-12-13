package build

import (
	"bytes"
	"strings"
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_encoding "bonanza.build/pkg/model/encoding"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_encoding_pb "bonanza.build/pkg/proto/model/encoding"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewChunkEncoders(t *testing.T) {
	encryptionKey := bytes.Repeat([]byte{0x42}, 32)
	referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
	maxObjectSizeBytes := uint32(referenceFormat.GetMaximumObjectSizeBytes())
	var factory model_encoding.BinaryEncoderFactory
	payload := []byte(strings.Repeat("The quick brown fox jumps over the lazy dog. ", 256))

	encodeToObject := func(t *testing.T, encoders protorecord.RepeatedMessage[model_encoding_pb.BinaryEncoderView], data []byte) (*object.Contents, []byte) {
		t.Helper()
		be, err := factory.NewDeterministicBinaryEncoder(encoders, maxObjectSizeBytes)
		require.NoError(t, err)
		encoded, params, err := be.EncodeBinary(bytes.Clone(data), 0)
		require.NoError(t, err)
		contents, err := referenceFormat.NewContents(nil, encoded)
		require.NoError(t, err)
		return contents, params
	}

	t.Run("DefaultZstdPreservesEncodedBytesAndReference", func(t *testing.T) {
		expectedEncoders := protorecord.ToView((&list_pb.ListBuilder[model_encoding_pb.BinaryEncoderView]{}).
			SetElements(protorecord.BuildRepeatedMessage(
				(&model_encoding_pb.BinaryEncoderBuilder{}).
					SetZstdCompressing((&wellknown.EmptyBuilder{}).Build()).
					Build(),
				newEncryptingEncoder(encryptionKey),
			)).Build()).GetElements()

		actualEncoders, err := newChunkEncoders(true, arguments.RemoteCacheCompressionCodec_Zstd, encryptionKey)
		require.NoError(t, err)
		require.Equal(t, 2, actualEncoders.Len())
		require.Equal(t, model_encoding_pb.BinaryEncoder_ZstdCompressing_case, actualEncoders.At(0).WhichEncoder())
		require.Equal(t, model_encoding_pb.BinaryEncoder_Encrypting_case, actualEncoders.At(1).WhichEncoder())

		expectedContents, expectedParams := encodeToObject(t, expectedEncoders, payload)
		actualContents, actualParams := encodeToObject(t, actualEncoders, payload)
		require.Equal(t, expectedContents.GetPayload(), actualContents.GetPayload())
		require.Equal(t, expectedContents.GetLocalReference(), actualContents.GetLocalReference())
		require.Equal(t, expectedParams, actualParams)
	})

	t.Run("DisabledCompressionIgnoresCodecSelection", func(t *testing.T) {
		expectedEncoders := protorecord.ToView((&list_pb.ListBuilder[model_encoding_pb.BinaryEncoderView]{}).
			SetElements(protorecord.BuildRepeatedMessage(
				newEncryptingEncoder(encryptionKey),
			)).Build()).GetElements()
		expectedContents, expectedParams := encodeToObject(t, expectedEncoders, payload)

		for _, codec := range []arguments.RemoteCacheCompressionCodec{
			arguments.RemoteCacheCompressionCodec_Zstd,
			arguments.RemoteCacheCompressionCodec_Minlz,
		} {
			actualEncoders, err := newChunkEncoders(false, codec, encryptionKey)
			require.NoError(t, err)
			require.Equal(t, 1, actualEncoders.Len())
			require.Equal(t, model_encoding_pb.BinaryEncoder_Encrypting_case, actualEncoders.At(0).WhichEncoder())

			actualContents, actualParams := encodeToObject(t, actualEncoders, payload)
			require.Equal(t, expectedContents.GetPayload(), actualContents.GetPayload())
			require.Equal(t, expectedContents.GetLocalReference(), actualContents.GetLocalReference())
			require.Equal(t, expectedParams, actualParams)
		}
	})

	t.Run("MinLZKeepsEncryptionLast", func(t *testing.T) {
		zstdEncoders, err := newChunkEncoders(true, arguments.RemoteCacheCompressionCodec_Zstd, encryptionKey)
		require.NoError(t, err)
		minlzEncoders, err := newChunkEncoders(true, arguments.RemoteCacheCompressionCodec_Minlz, encryptionKey)
		require.NoError(t, err)
		require.Equal(t, 2, minlzEncoders.Len())
		require.Equal(t, model_encoding_pb.BinaryEncoder_MinlzCompressing_case, minlzEncoders.At(0).WhichEncoder())
		require.Equal(t, model_encoding_pb.BinaryEncoder_Encrypting_case, minlzEncoders.At(1).WhichEncoder())

		zstdContents, _ := encodeToObject(t, zstdEncoders, payload)
		minlzContents, minlzParams := encodeToObject(t, minlzEncoders, payload)
		require.NotEqual(t, zstdContents.GetLocalReference(), minlzContents.GetLocalReference())

		minlzBE, err := factory.NewDeterministicBinaryEncoder(minlzEncoders, maxObjectSizeBytes)
		require.NoError(t, err)
		decoded, err := minlzBE.DecodeBinary(minlzContents.GetPayload(), minlzParams)
		require.NoError(t, err)
		require.Equal(t, payload, decoded)

		// Decoding MinLZ-encoded ciphertext with the Zstandard
		// encoder chain must fail authentication because the
		// encoder configuration is included in the AEAD AAD.
		zstdBE, err := factory.NewDeterministicBinaryEncoder(zstdEncoders, maxObjectSizeBytes)
		require.NoError(t, err)
		_, err = zstdBE.DecodeBinary(minlzContents.GetPayload(), minlzParams)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("UnknownCodecRejected", func(t *testing.T) {
		_, err := newChunkEncoders(true, arguments.RemoteCacheCompressionCodec(99), encryptionKey)
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Unknown remote cache compression codec 99"), err)
	})
}
