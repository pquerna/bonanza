package tag

import (
	"os"
)

// PrototypeVerificationMode selects at which places signatures of tag
// values are verified by storage. It only exists to be able to measure
// the cost of the individual verifications.
//
// Storage shards always verify signatures of values received through
// UpdateTag before storing them, as storage shards in
// PrototypeVerificationModeBoundary trust records they wrote
// themselves. No mode can disable this. Clients of storage always
// verify signatures as well.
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
	PrototypeVerificationModeBoundary
)

// GetPrototypeVerificationMode returns the verification mode that was
// selected through the BONANZA_PROTO_C3 environment variable.
func GetPrototypeVerificationMode() PrototypeVerificationMode {
	return ParsePrototypeVerificationMode(os.Getenv("BONANZA_PROTO_C3"))
}

// ParsePrototypeVerificationMode converts the value of the
// BONANZA_PROTO_C3 environment variable to a verification mode. Any
// value that is not recognized, including "client-only" that was
// supported previously, selects PrototypeVerificationModeAll.
func ParsePrototypeVerificationMode(s string) PrototypeVerificationMode {
	switch s {
	case "boundary":
		return PrototypeVerificationModeBoundary
	default:
		return PrototypeVerificationModeAll
	}
}

// VerifySignaturesOnShardRead returns whether storage shards verify the
// signatures of records each time they are read from disk.
func (m PrototypeVerificationMode) VerifySignaturesOnShardRead() bool {
	return m == PrototypeVerificationModeAll
}

// VerifySignaturesInFrontend returns whether storage frontends verify
// the signatures of values returned by storage shards.
func (m PrototypeVerificationMode) VerifySignaturesInFrontend() bool {
	return m == PrototypeVerificationModeAll
}
