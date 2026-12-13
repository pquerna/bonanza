package local

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"time"

	object_pb "bonanza.build/pkg/proto/storage/object"
	"bonanza.build/pkg/storage/object"
	object_flatbacked "bonanza.build/pkg/storage/object/flatbacked"
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// blockDeviceBackedReferenceTagRecordSize is the size of a
	// single serialized record in bytes. In serialized form, a
	// record contains the following fields:
	//
	// - Key signature Ed1559 public key  32 bytes
	// - Key hash                         32 bytes
	// - Value SHA256_V1 local reference  40 bytes
	// - Value timestamp                   8 bytes
	// - Signed value Ed25519 signature   64 bytes
	// - Lease                             8 bytes
	// - Hash table probing attempt        1 bytes
	// - FNV-1a checksum of the above      8 bytes
	//                            Total: 193 bytes
	blockDeviceBackedReferenceTagRecordChecksumOffset = ed25519.PublicKeySize + sha256.Size + object.SHA256V1ReferenceSizeBytes + 8 + ed25519.SignatureSize + 8 + 1
	blockDeviceBackedReferenceTagRecordSize           = blockDeviceBackedReferenceTagRecordChecksumOffset + 8

	// blockDeviceBackedReferenceTagRecordUnverifiedChecksumMask is
	// XORed into the checksum of records whose signature was not
	// verified before they were written. This prevents such
	// records from being trusted by storage shards that only trust
	// records that were verified before they were written.
	blockDeviceBackedReferenceTagRecordUnverifiedChecksumMask = 0x9e3779b97f4a7c15
)

type blockDeviceBackedTagRecordArray struct {
	device                        blockdevice.BlockDevice
	verifySignaturesOnRead        bool
	signaturesVerifiedBeforeWrite bool
}

// blockDeviceBackedReferenceTagRecordChecksum computes the checksum
// that is stored at the end of every record. It allows records that
// were never written, were written partially or got corrupted to be
// told apart from valid ones, without verifying the signature of the
// value. It provides no protection against a party that is able to
// write to the block device.
func blockDeviceBackedReferenceTagRecordChecksum(record *[blockDeviceBackedReferenceTagRecordSize]byte) uint64 {
	h := uint64(14695981039346656037)
	for _, c := range record[:blockDeviceBackedReferenceTagRecordChecksumOffset] {
		h = (h ^ uint64(c)) * 1099511628211
	}
	return h
}

// NewBlockDeviceBackedReferenceTagRecordArray creates a record array
// for storing tags that is backed by a block device. By using a block
// device, tags can be persisted across restarts.
//
// Records carry a checksum to detect corruption. If
// verifySignaturesOnRead is set, the signature of the value is
// verified every time a record is read, which includes the reads that
// are performed as part of writes.
//
// signaturesVerifiedBeforeWrite indicates whether the caller verifies
// signatures of values before writing them. This is recorded in the
// checksum of every record. If verifySignaturesOnRead is not set, the
// signatures of records that were verified before being written are
// not verified upon reading. Records that were written without
// verification, for example by a storage shard that previously ran
// with a different configuration on the same block device, are then
// only trusted if signaturesVerifiedBeforeWrite is not set either.
func NewBlockDeviceBackedReferenceTagRecordArray(device blockdevice.BlockDevice, verifySignaturesOnRead, signaturesVerifiedBeforeWrite bool) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return &blockDeviceBackedTagRecordArray{
		device:                        device,
		verifySignaturesOnRead:        verifySignaturesOnRead,
		signaturesVerifiedBeforeWrite: signaturesVerifiedBeforeWrite,
	}
}

func (lra *blockDeviceBackedTagRecordArray) Get(index uint64, unused struct{}) (lossymap.Record[tag.Key, ValueWithLease], error) {
	// Read the record from disk.
	var record [blockDeviceBackedReferenceTagRecordSize]byte
	if _, err := lra.device.ReadAt(record[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, err
	}

	verifySignature := lra.verifySignaturesOnRead
	switch checksum, expectedChecksum := binary.LittleEndian.Uint64(record[blockDeviceBackedReferenceTagRecordChecksumOffset:]), blockDeviceBackedReferenceTagRecordChecksum(&record); checksum {
	case expectedChecksum:
		// Record was verified before it was written.
	case expectedChecksum ^ blockDeviceBackedReferenceTagRecordUnverifiedChecksumMask:
		// Record was written without being verified. Only
		// trust it if records are never verified.
		if lra.signaturesVerifiedBeforeWrite {
			verifySignature = true
		}
	default:
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}

	// Read the tag.
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(record[:]),
		Hash:               *(*[sha256.Size]byte)(record[ed25519.PublicKeySize:]),
	}

	// Read the value.
	valueReference, err := object.SHA256V1ReferenceFormat.NewLocalReference(
		record[ed25519.PublicKeySize+sha256.Size : ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes],
	)
	if err != nil {
		return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
	}
	valueTimestamp := int64(binary.LittleEndian.Uint64(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes:]))

	value := tag.Value{
		Reference: valueReference,
		Timestamp: time.Unix(valueTimestamp/1e9, valueTimestamp%1e9),
	}
	signature := (*[ed25519.SignatureSize]byte)(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8:])
	var signedValue tag.SignedValue
	if verifySignature {
		// Verify the value's signature.
		signedValue, err = key.VerifySignature(value, signature)
		if err != nil {
			return lossymap.Record[tag.Key, ValueWithLease]{}, lossymap.ErrRecordInvalidOrExpired
		}
	} else {
		// The signature was verified when the record was
		// written, and the checksum matches.
		signedValue = tag.SignedValue{
			Value:     value,
			Signature: *signature,
		}
	}

	return lossymap.Record[tag.Key, ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{
			Key:     key,
			Attempt: uint8(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize+8]),
		},
		Value: ValueWithLease{
			SignedValue: signedValue,
			Lease:       object_flatbacked.Lease(binary.LittleEndian.Uint64(record[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize:])),
		},
	}, nil
}

func (lra *blockDeviceBackedTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) error {
	valueReference := record.Value.SignedValue.Value.Reference
	if valueReference.GetReferenceFormat().ToProto() != object_pb.ReferenceFormat_SHA256_V1 {
		return status.Error(codes.Unimplemented, "This implementation only supports reference format SHA256_V1")
	}

	// Marshal the reference and lease.
	var rawRecord [blockDeviceBackedReferenceTagRecordSize]byte
	copy(rawRecord[:], record.RecordKey.Key.SignaturePublicKey[:])
	copy(rawRecord[ed25519.PublicKeySize:], record.RecordKey.Key.Hash[:])
	copy(rawRecord[ed25519.PublicKeySize+sha256.Size:], valueReference.GetRawReference())
	binary.LittleEndian.PutUint64(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes:], uint64(record.Value.SignedValue.Value.Timestamp.UnixNano()))
	copy(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8:], record.Value.SignedValue.Signature[:])
	binary.LittleEndian.PutUint64(rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize:], uint64(record.Value.Lease))
	rawRecord[ed25519.PublicKeySize+sha256.Size+object.SHA256V1ReferenceSizeBytes+8+ed25519.SignatureSize+8] = record.RecordKey.Attempt
	checksum := blockDeviceBackedReferenceTagRecordChecksum(&rawRecord)
	if !lra.signaturesVerifiedBeforeWrite {
		checksum ^= blockDeviceBackedReferenceTagRecordUnverifiedChecksumMask
	}
	binary.LittleEndian.PutUint64(rawRecord[blockDeviceBackedReferenceTagRecordChecksumOffset:], checksum)

	if _, err := lra.device.WriteAt(rawRecord[:], int64(index)*blockDeviceBackedReferenceTagRecordSize); err != nil {
		return util.StatusWrap(err, "Failed to write lease record")
	}
	return nil
}

func (*blockDeviceBackedTagRecordArray) Drop(record lossymap.Record[tag.Key, ValueWithLease], unused struct{}) {
}
