package encoding

import (
	"unique"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/minio/minlz"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type minlzCompressingBinaryEncoder struct {
	maximumDecodedSizeBytes uint32
}

func (be *minlzCompressingBinaryEncoder) DecodeBinary(in, parameters []byte) ([]byte, error) {
	if len(parameters) > 0 {
		return nil, status.Error(codes.InvalidArgument, "Unexpected decoding parameters")
	}
	if len(in) == 0 {
		return []byte{}, nil
	}
	isMinLZ, decodedSize, err := minlz.IsMinLZ(in)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid MinLZ block header")
	}
	if !isMinLZ {
		return nil, status.Error(codes.InvalidArgument, "Input is not a MinLZ block")
	}
	if decodedSize <= 0 {
		return nil, status.Error(codes.InvalidArgument, "Non-empty MinLZ block has zero decoded size")
	}
	if uint64(decodedSize) > uint64(be.maximumDecodedSizeBytes) {
		return nil, status.Errorf(
			codes.InvalidArgument,
			"Decompressed data is %d bytes in size, which exceeds the permitted maximum of %d bytes",
			decodedSize,
			be.maximumDecodedSizeBytes,
		)
	}
	decoded, err := minlz.Decode(make([]byte, decodedSize), in)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to decompress data")
	}
	if len(decoded) != decodedSize {
		return nil, status.Errorf(
			codes.InvalidArgument,
			"Size of decompressed output is %d bytes, which differs from declared size of %d bytes",
			len(decoded),
			decodedSize,
		)
	}
	return decoded, nil
}

type minlzCompressingBinaryEncoderKey struct {
	maximumDecodedSizeBytes uint32
}

func (be *minlzCompressingBinaryEncoder) AppendUniqueDecodingKeys(keys []unique.Handle[any]) []unique.Handle[any] {
	return append(keys, unique.Make[any](minlzCompressingBinaryEncoderKey{
		maximumDecodedSizeBytes: be.maximumDecodedSizeBytes,
	}))
}

// IsAutoDetecting returns false. MinLZ blocks contain no checksum, so
// data that happens to parse as a valid block would be decoded without
// error.
func (minlzCompressingBinaryEncoder) IsAutoDetecting() bool {
	return false
}

func (minlzCompressingBinaryEncoder) GetDecodingParametersSizeBytes() int {
	return 0
}

// GetEncodingCapacityBytes returns the size of the data, as compressed
// data is written into a newly allocated buffer.
func (minlzCompressingBinaryEncoder) GetEncodingCapacityBytes(sizeBytes int) int {
	return sizeBytes
}

// compressMinLZWithPrefix compresses the data stored in buf[offset:]
// into a newly allocated buffer, which starts with a copy of
// buf[:offset].
func compressMinLZWithPrefix(buf []byte, offset int) ([]byte, error) {
	if len(buf) == offset {
		return buf, nil
	}
	compressed, err := minlz.Encode(nil, buf[offset:], minlz.LevelBalancedSIMD)
	if err != nil {
		return nil, util.StatusWrapWithCode(err, codes.InvalidArgument, "Failed to compress data")
	}
	newBuf := make([]byte, offset, offset+len(compressed))
	copy(newBuf, buf[:offset])
	return append(newBuf, compressed...), nil
}

type minlzCompressingDeterministicBinaryEncoder struct {
	minlzCompressingBinaryEncoder
}

// NewMinLZCompressingDeterministicBinaryEncoder creates a
// DeterministicBinaryEncoder that encodes data by compressing it using
// MinLZ block encoding.
func NewMinLZCompressingDeterministicBinaryEncoder(maximumDecodedSizeBytes uint32) DeterministicBinaryEncoder {
	return &minlzCompressingDeterministicBinaryEncoder{
		minlzCompressingBinaryEncoder: minlzCompressingBinaryEncoder{
			maximumDecodedSizeBytes: maximumDecodedSizeBytes,
		},
	}
}

func (minlzCompressingDeterministicBinaryEncoder) EncodeBinary(buf []byte, offset int) ([]byte, []byte, error) {
	encoded, err := compressMinLZWithPrefix(buf, offset)
	if err != nil {
		return nil, nil, err
	}
	return encoded, nil, nil
}

type minlzCompressingKeyedBinaryEncoder struct {
	minlzCompressingBinaryEncoder
}

// NewMinLZCompressingKeyedBinaryEncoder creates a KeyedBinaryEncoder
// that encodes data by compressing it using MinLZ block encoding.
func NewMinLZCompressingKeyedBinaryEncoder(maximumDecodedSizeBytes uint32) KeyedBinaryEncoder {
	return &minlzCompressingKeyedBinaryEncoder{
		minlzCompressingBinaryEncoder: minlzCompressingBinaryEncoder{
			maximumDecodedSizeBytes: maximumDecodedSizeBytes,
		},
	}
}

func (minlzCompressingKeyedBinaryEncoder) EncodeBinary(buf []byte, offset int, parameters []byte) ([]byte, error) {
	if len(parameters) > 0 {
		return nil, status.Error(codes.InvalidArgument, "Unexpected decoding parameters")
	}
	return compressMinLZWithPrefix(buf, offset)
}
