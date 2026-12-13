package encoding_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_encoding "bonanza.build/pkg/model/encoding"
	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/klauspost/compress/s2"
	"github.com/minio/minlz"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func deterministicIncompressibleBytes(length int) []byte {
	out := make([]byte, 0, length)
	var counter [8]byte
	for i := uint64(0); len(out) < length; i++ {
		binary.LittleEndian.PutUint64(counter[:], i)
		sum := sha256.Sum256(counter[:])
		out = append(out, sum[:]...)
	}
	return out[:length]
}

func deterministicStructuredBytes(length int) []byte {
	var b bytes.Buffer
	b.Grow(length)
	for i := 0; b.Len() < length; i++ {
		fmt.Fprintf(&b, "section_%04d: symbol=llvm_codegen_pass_%02d offset=0x%08x flags=0x%04x\n", i, i%17, i*64, (i*131)&0xffff)
	}
	return b.Bytes()[:length]
}

func deterministicBinaryLikeBytes(length int) []byte {
	out := make([]byte, length)
	for i := 0; i < length; i++ {
		switch {
		case i%256 < 32:
			out[i] = 0
		case i%256 < 128:
			out[i] = byte((i/4)*37 + (i%4)*11)
		case i%256 < 192:
			out[i] = byte(i % 29)
		default:
			out[i] = byte((i>>8)^i) & 0x3f
		}
	}
	return out
}

func TestMinLZCompressingBinaryEncoder(t *testing.T) {
	deterministicEncoder := model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1 << 20)
	keyedEncoder := model_encoding.NewMinLZCompressingKeyedBinaryEncoder(1 << 20)

	t.Run("Metadata", func(t *testing.T) {
		require.False(t, deterministicEncoder.IsAutoDetecting())
		require.Equal(t, 0, deterministicEncoder.GetDecodingParametersSizeBytes())
		require.Equal(t, 1234, deterministicEncoder.GetEncodingCapacityBytes(1234))

		require.False(t, keyedEncoder.IsAutoDetecting())
		require.Equal(t, 0, keyedEncoder.GetDecodingParametersSizeBytes())
		require.Equal(t, 1234, keyedEncoder.GetEncodingCapacityBytes(1234))
	})

	t.Run("EncodeBinary", func(t *testing.T) {
		t.Run("Empty", func(t *testing.T) {
			encodedData, decodingState, err := deterministicEncoder.EncodeBinary([]byte("Prefix"), 6)
			require.NoError(t, err)
			require.Equal(t, []byte("Prefix"), encodedData)
			require.Empty(t, decodingState)

			encodedKeyed, err := keyedEncoder.EncodeBinary([]byte("Prefix"), 6, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("Prefix"), encodedKeyed)
		})

		t.Run("Prefix", func(t *testing.T) {
			// Compressed data is written into a new buffer,
			// which should start with a copy of the prefix.
			suffix := deterministicStructuredBytes(4096)
			buf := append([]byte("Prefix"), suffix...)
			encodedData, decodingState, err := deterministicEncoder.EncodeBinary(bytes.Clone(buf), 6)
			require.NoError(t, err)
			require.Equal(t, []byte("Prefix"), encodedData[:6])
			require.Empty(t, decodingState)

			decodedData, err := deterministicEncoder.DecodeBinary(encodedData[6:], nil)
			require.NoError(t, err)
			require.Equal(t, suffix, decodedData)

			encodedKeyed, err := keyedEncoder.EncodeBinary(bytes.Clone(buf), 6, nil)
			require.NoError(t, err)
			require.Equal(t, encodedData, encodedKeyed)
		})

		t.Run("KeyedUnexpectedParameters", func(t *testing.T) {
			_, err := keyedEncoder.EncodeBinary([]byte("PrefixHello"), 6, []byte{1})
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Unexpected decoding parameters"), err)
		})

		t.Run("TooLarge", func(t *testing.T) {
			// Inputs exceeding minlz.MaxBlockSize must fail cleanly.
			oversized := make([]byte, minlz.MaxBlockSize+1)
			_, _, err := deterministicEncoder.EncodeBinary(oversized, 0)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	})

	t.Run("DecodeBinary", func(t *testing.T) {
		t.Run("Empty", func(t *testing.T) {
			decodedData, err := deterministicEncoder.DecodeBinary(nil, nil)
			require.NoError(t, err)
			require.Empty(t, decodedData)

			decodedData, err = keyedEncoder.DecodeBinary([]byte{}, nil)
			require.NoError(t, err)
			require.Empty(t, decodedData)
		})

		t.Run("UnexpectedParameters", func(t *testing.T) {
			_, err := deterministicEncoder.DecodeBinary(nil, []byte{1})
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Unexpected decoding parameters"), err)
		})

		t.Run("EmptyMinLZBlockRejected", func(t *testing.T) {
			_, err := deterministicEncoder.DecodeBinary([]byte{0x00}, nil)
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Non-empty MinLZ block has zero decoded size"), err)
		})

		t.Run("WrongCodecZstdRejected", func(t *testing.T) {
			zstdEncoder := model_encoding.NewZstdCompressingDeterministicBinaryEncoder(1 << 20)
			data := deterministicStructuredBytes(4096)

			zstdEncoded, _, err := zstdEncoder.EncodeBinary(bytes.Clone(data), 0)
			require.NoError(t, err)
			_, err = deterministicEncoder.DecodeBinary(zstdEncoded, nil)
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Input is not a MinLZ block"), err)

			// Conversely, canonical Zstandard must reject both
			// SIMD type-1 and literal MinLZ blocks.
			minlzSIMD, _, err := deterministicEncoder.EncodeBinary(bytes.Clone(data), 0)
			require.NoError(t, err)
			_, err = zstdEncoder.DecodeBinary(minlzSIMD, nil)
			require.Equal(t, codes.InvalidArgument, status.Code(err))

			minlzLiteral, _, err := deterministicEncoder.EncodeBinary([]byte("short"), 0)
			require.NoError(t, err)
			_, err = zstdEncoder.DecodeBinary(minlzLiteral, nil)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})

		t.Run("SnappyS2FallbackRejected", func(t *testing.T) {
			s2Encoded := s2.Encode(nil, deterministicStructuredBytes(4096))
			_, err := deterministicEncoder.DecodeBinary(s2Encoded, nil)
			testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Input is not a MinLZ block"), err)
		})

		t.Run("ClassicMinLZBlockAcceptedWithinLimit", func(t *testing.T) {
			data := deterministicStructuredBytes(4096)
			classic, err := minlz.Encode(nil, data, minlz.LevelBalanced)
			require.NoError(t, err)
			decoded, err := deterministicEncoder.DecodeBinary(classic, nil)
			require.NoError(t, err)
			require.Equal(t, data, decoded)

			smallLimitEncoder := model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1024)
			_, err = smallLimitEncoder.DecodeBinary(classic, nil)
			testutil.RequireEqualStatus(
				t,
				status.Error(codes.InvalidArgument, "Decompressed data is 4096 bytes in size, which exceeds the permitted maximum of 1024 bytes"),
				err,
			)
		})

		t.Run("TruncatedAndCorrupted", func(t *testing.T) {
			data := deterministicStructuredBytes(8192)
			encoded, _, err := deterministicEncoder.EncodeBinary(bytes.Clone(data), 0)
			require.NoError(t, err)
			require.Greater(t, len(encoded), 16)

			// Truncated at every prefix length.
			for cut := 1; cut < len(encoded); cut++ {
				if cut == 2 && encoded[0] == 0 && encoded[1] == 0 {
					continue
				}
				_, err := deterministicEncoder.DecodeBinary(encoded[:cut], nil)
				require.Equal(t, codes.InvalidArgument, status.Code(err), "cut=%d", cut)
			}

			// Truncated literal header.
			_, err = deterministicEncoder.DecodeBinary([]byte{0x00, 0x00}, nil)
			require.Equal(t, codes.InvalidArgument, status.Code(err))

			// Corrupted payload bytes inside SIMD block.
			corrupted := bytes.Clone(encoded)
			corrupted[len(corrupted)/2] ^= 0xff
			corrupted[len(corrupted)-1] ^= 0x55
			_, err = deterministicEncoder.DecodeBinary(corrupted, nil)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})

		t.Run("OversizedDeclaredLengthRejectedBeforeDecode", func(t *testing.T) {
			smallLimitEncoder := model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1024)

			// Craft a tiny SIMD header claiming 2 MiB decoded size.
			crafted := make([]byte, 0, 16)
			crafted = append(crafted, 0x00)
			crafted = binary.AppendUvarint(crafted, uint64(1<<24|(2<<20)))
			crafted = append(crafted, 0x00, 0x00, 0x00, 0x00)
			_, err := smallLimitEncoder.DecodeBinary(crafted, nil)
			testutil.RequireEqualStatus(
				t,
				status.Error(codes.InvalidArgument, "Decompressed data is 2097152 bytes in size, which exceeds the permitted maximum of 1024 bytes"),
				err,
			)

			// Real SIMD block exceeding limit by 1 byte.
			encodedSIMD, _, err := deterministicEncoder.EncodeBinary(deterministicStructuredBytes(1025), 0)
			require.NoError(t, err)
			_, err = smallLimitEncoder.DecodeBinary(encodedSIMD, nil)
			testutil.RequireEqualStatus(
				t,
				status.Error(codes.InvalidArgument, "Decompressed data is 1025 bytes in size, which exceeds the permitted maximum of 1024 bytes"),
				err,
			)

			// Real literal block exceeding limit by 1 byte.
			encodedLit, _, err := deterministicEncoder.EncodeBinary(deterministicIncompressibleBytes(1025), 0)
			require.NoError(t, err)
			_, err = smallLimitEncoder.DecodeBinary(encodedLit, nil)
			testutil.RequireEqualStatus(
				t,
				status.Error(codes.InvalidArgument, "Decompressed data is 1025 bytes in size, which exceeds the permitted maximum of 1024 bytes"),
				err,
			)
		})
	})

	t.Run("WorstCaseExpansionFitsObjectSizeLimit", func(t *testing.T) {
		// Bonanza file chunks are up to 512 KiB (or at most
		// maximumObjectSizeBytes/2 for RepMax), wrapped in a
		// google.protobuf.BytesValue, compressed, then padded
		// with PADME and encrypted with AES-GCM-SIV.
		referenceFormat := util.Must(object.NewReferenceFormat(object_pb.ReferenceFormat_SHA256_V1))
		maxObjectSizeBytes := uint32(referenceFormat.GetMaximumObjectSizeBytes())
		encryptingEncoder, err := model_encoding.NewEncryptingDeterministicBinaryEncoder(
			bytes.Repeat([]byte{0x77}, 32),
			[]byte("aad"),
		)
		require.NoError(t, err)
		chained := model_encoding.NewChainedDeterministicBinaryEncoder([]model_encoding.DeterministicBinaryEncoder{
			model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(maxObjectSizeBytes),
			encryptingEncoder,
		})

		for _, chunkSize := range []int{64 << 10, 512 << 10, (1 << 20) - 1} {
			incompressible := deterministicIncompressibleBytes(chunkSize)
			chunkMsg := (&wellknown.BytesValueBuilder{}).SetValue(incompressible)
			chunkSizeBytes, _ := chunkMsg.ComputeSize()
			buf := make([]byte, 0, max(int(chunkSizeBytes), chained.GetEncodingCapacityBytes(int(chunkSizeBytes))))
			encoded, params, err := chained.EncodeBinary(chunkMsg.AppendTo(buf), 0)
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), int(maxObjectSizeBytes))

			contents, err := referenceFormat.NewContents(nil, encoded)
			require.NoError(t, err)
			decoded, err := chained.DecodeBinary(contents.GetPayload(), params)
			require.NoError(t, err)
			require.Equal(t, chunkMsg.AppendTo(nil), decoded)
		}
	})

	t.Run("RandomEncodeDecode", func(t *testing.T) {
		original := make([]byte, 10000)
		for _, length := range []int{0, 1, 2, 15, 16, 17, 63, 64, 65, 128, 1024, 4096, 10000} {
			n, err := rand.Read(original[:length])
			require.NoError(t, err)
			require.Equal(t, length, n)

			encoded, decodingState, err := deterministicEncoder.EncodeBinary(bytes.Clone(original[:length]), 0)
			require.NoError(t, err)
			require.Empty(t, decodingState)

			decoded, err := deterministicEncoder.DecodeBinary(encoded, decodingState)
			require.NoError(t, err)
			require.Equal(t, original[:length], decoded)
		}
	})

	t.Run("AppendUniqueDecodingKeys", func(t *testing.T) {
		t.Run("Equal", func(t *testing.T) {
			require.Equal(
				t,
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
			)
		})

		t.Run("NotEqualLimit", func(t *testing.T) {
			require.NotEqual(
				t,
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<19).
					AppendUniqueDecodingKeys(nil),
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
			)
		})

		t.Run("NotEqualToZstd", func(t *testing.T) {
			require.NotEqual(
				t,
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
				model_encoding.NewZstdCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
			)
		})

		t.Run("DeterministicAndKeyed", func(t *testing.T) {
			require.Equal(
				t,
				model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
				model_encoding.NewMinLZCompressingKeyedBinaryEncoder(1<<20).
					AppendUniqueDecodingKeys(nil),
			)
		})
	})
}

func TestMinLZCompressingGoldenVectors(t *testing.T) {
	// Pin exact encoded output for fixed inputs across literal
	// fallbacks and both <=64 KiB and >64 KiB type-1 block parser paths.
	// Any change to these digests indicates a wire-format drift that
	// would break content-addressed object identity and requires a
	// new BinaryEncoder variant.
	encoder := model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(1 << 20)

	for _, tc := range []struct {
		name           string
		input          []byte
		expectSIMD     bool
		expectedLen    int
		expectedSHA256 string
		expectedBytes  []byte
	}{
		{
			name:           "LiteralSmall",
			input:          []byte("Hello, MinLZ!"),
			expectSIMD:     false,
			expectedLen:    15,
			expectedSHA256: "cc37c445a302a1daf3270e57b063deb477a14d277992fe8278efab4bd277bd1e",
			expectedBytes:  append([]byte{0x00, 0x00}, []byte("Hello, MinLZ!")...),
		},
		{
			name:           "LiteralIncompressible256B",
			input:          deterministicIncompressibleBytes(256),
			expectSIMD:     false,
			expectedLen:    258,
			expectedSHA256: "6ea86aac9461e09bf76df6736a676fac89fe03a492771f84d5631c176f7e17da",
		},
		{
			name:           "SIMDType1Small8KiB",
			input:          deterministicStructuredBytes(8 << 10),
			expectSIMD:     true,
			expectedLen:    1263,
			expectedSHA256: "8e045c944650c3c3b1940f9cdd7724f8e6c2618b44909e90f2aef951b94a28c0",
		},
		{
			name:           "SIMDType1Large96KiB",
			input:          deterministicStructuredBytes(96 << 10),
			expectSIMD:     true,
			expectedLen:    12882,
			expectedSHA256: "f570db50f468dc9df63e4b5d5206ca7699eabf1977417d645896e820497743e4",
		},
		{
			name:           "SIMDType1Binary128KiB",
			input:          deterministicBinaryLikeBytes(128 << 10),
			expectSIMD:     true,
			expectedLen:    10826,
			expectedSHA256: "420c2af48fc269252a1bbc8cb996c47284a59441835ed28466ad94b7882a1ca7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, params, err := encoder.EncodeBinary(bytes.Clone(tc.input), 0)
			require.NoError(t, err)
			require.Empty(t, params)
			require.NotEmpty(t, encoded)
			require.Equal(t, byte(0x00), encoded[0])

			v, n := binary.Uvarint(encoded[1:])
			require.Greater(t, n, 0)
			if tc.expectSIMD {
				require.Equal(t, uint64(1), v>>24, "expected genuine type-1 SIMD block")
				require.Equal(t, uint64(len(tc.input)), v&(1<<24-1))
			} else {
				require.Equal(t, uint64(0), v, "expected literal fallback block")
			}

			sum := sha256.Sum256(encoded)
			require.Equal(t, tc.expectedLen, len(encoded), "encoded len=%d sha256=%s", len(encoded), hex.EncodeToString(sum[:]))
			require.Equal(t, tc.expectedSHA256, hex.EncodeToString(sum[:]), "encoded len=%d", len(encoded))
			if tc.expectedBytes != nil {
				require.Equal(t, tc.expectedBytes, encoded)
			}

			decoded, err := encoder.DecodeBinary(encoded, nil)
			require.NoError(t, err)
			require.Equal(t, tc.input, decoded)
		})
	}
}

func FuzzMinLZCompressingDecodeBinary(f *testing.F) {
	const maximumDecodedSizeBytes = 64 << 10
	encoder := model_encoding.NewMinLZCompressingDeterministicBinaryEncoder(maximumDecodedSizeBytes)

	f.Add([]byte{})
	f.Add([]byte{0x00})
	f.Add([]byte{0x00, 0x00})
	f.Add([]byte{0x00, 0x00, 'a', 'b', 'c'})
	f.Add([]byte(strings.Repeat("not-minlz", 4)))
	if simdSmall, _, err := encoder.EncodeBinary(deterministicStructuredBytes(4096), 0); err == nil {
		f.Add(simdSmall)
	}
	if lit, _, err := encoder.EncodeBinary(deterministicIncompressibleBytes(256), 0); err == nil {
		f.Add(lit)
	}
	f.Add(s2.Encode(nil, deterministicStructuredBytes(512)))

	f.Fuzz(func(t *testing.T, data []byte) {
		decoded, err := encoder.DecodeBinary(data, nil)
		if err != nil {
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			return
		}
		require.LessOrEqual(t, len(decoded), maximumDecodedSizeBytes)
		if len(data) == 0 {
			require.Empty(t, decoded)
		} else {
			require.NotEmpty(t, decoded)
		}
	})
}
