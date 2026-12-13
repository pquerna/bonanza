package tag

import (
	"os"
)

// PrototypeVerificationMode selects at which places signatures of tag
// values are verified by storage. It only exists to be able to measure
// the cost of the individual verifications.
//
// TODO: This is read from the environment in the prototype. If any of
// this were to be kept, it would have to become part of the
// configuration of bonanza_storage_shard and bonanza_storage_frontend.
type PrototypeVerificationMode int

const (
	// PrototypeVerificationModeAll verifies signatures at all
	// places at which they are verified today: when a storage
	// shard reads a record from disk (which includes the read that
	// is part of every write), when a storage shard receives
	// UpdateTag, and when a storage frontend receives a response
	// from a storage shard.
	PrototypeVerificationModeAll PrototypeVerificationMode = iota
	// PrototypeVerificationModeBoundary only verifies signatures
	// when a tag enters a storage shard through UpdateTag. Records
	// read from disk are only checked against a checksum, and
	// storage frontends trust the responses of storage shards.
	// Records that were written without verification, by a storage
	// shard running in PrototypeVerificationModeClientOnly, are
	// still verified upon reading.
	PrototypeVerificationModeBoundary
	// PrototypeVerificationModeClientOnly performs no verification
	// inside storage shards, nor of responses of storage shards in
	// storage frontends. Only clients of storage (and the storage
	// frontend's DAG uploader, which is not on the read path)
	// verify signatures.
	PrototypeVerificationModeClientOnly
)

// GetPrototypeVerificationMode returns the verification mode that was
// selected through the BONANZA_PROTO_C3 environment variable.
func GetPrototypeVerificationMode() PrototypeVerificationMode {
	return ParsePrototypeVerificationMode(os.Getenv("BONANZA_PROTO_C3"))
}

// ParsePrototypeVerificationMode converts the value of the
// BONANZA_PROTO_C3 environment variable to a verification mode. Any
// value that is not recognized selects PrototypeVerificationModeAll.
func ParsePrototypeVerificationMode(s string) PrototypeVerificationMode {
	switch s {
	case "boundary":
		return PrototypeVerificationModeBoundary
	case "client-only":
		return PrototypeVerificationModeClientOnly
	default:
		return PrototypeVerificationModeAll
	}
}

// VerifySignaturesOnShardRead returns whether storage shards verify the
// signatures of records each time they are read from disk.
func (m PrototypeVerificationMode) VerifySignaturesOnShardRead() bool {
	return m == PrototypeVerificationModeAll
}

// VerifySignaturesOnShardUpdate returns whether storage shards verify
// the signatures of values received through UpdateTag before storing
// them.
func (m PrototypeVerificationMode) VerifySignaturesOnShardUpdate() bool {
	return m != PrototypeVerificationModeClientOnly
}

// VerifySignaturesInFrontend returns whether storage frontends verify
// the signatures of values returned by storage shards.
func (m PrototypeVerificationMode) VerifySignaturesInFrontend() bool {
	return m == PrototypeVerificationModeAll
}
