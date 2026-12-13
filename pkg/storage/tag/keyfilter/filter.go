// Package keyfilter provides a Bloom filter of tag keys. Storage shards
// maintain one for the tags they store, so that storage frontends can
// answer lookups of tags that are certainly absent without contacting
// the shard.
package keyfilter

import (
	"encoding/binary"
	"sync/atomic"

	"bonanza.build/pkg/storage/tag"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HashCount is the number of bit positions set for every key. Seven
// positions minimize the false positive rate at about ten bits per key.
const HashCount = 7

// Filter is a Bloom filter of tag keys. It is safe for concurrent use.
// Keys can only be added, never removed. A filter therefore never
// reports a key that was added as absent, but reports more false
// positives as keys are added over time.
type Filter struct {
	words []uint64
}

// New creates an empty filter that is sizeBytes in size, rounded up to
// a multiple of eight bytes.
func New(sizeBytes int) *Filter {
	return &Filter{
		words: make([]uint64, (sizeBytes+7)/8),
	}
}

// NewFromBytes creates a filter from the representation returned by
// Bytes().
func NewFromBytes(data []byte) (*Filter, error) {
	if len(data) == 0 || len(data)%8 != 0 {
		return nil, status.Errorf(codes.InvalidArgument, "Filter is %d bytes in size, which is not a positive multiple of 8 bytes", len(data))
	}
	f := &Filter{words: make([]uint64, len(data)/8)}
	for i := range f.words {
		f.words[i] = binary.LittleEndian.Uint64(data[i*8:])
	}
	return f, nil
}

// bitIndices calls fn for each of the bit positions of a key. Tag key
// hashes are SHA-256 hashes, so their bytes can be used directly,
// combined using double hashing. The public key is mixed in, as the
// same hash may be used with different signing keys.
func (f *Filter) bitIndices(key tag.Key, fn func(word int, mask uint64)) {
	bits := uint64(len(f.words)) * 64
	h1 := binary.LittleEndian.Uint64(key.Hash[0:]) ^ binary.LittleEndian.Uint64(key.SignaturePublicKey[0:])
	h2 := binary.LittleEndian.Uint64(key.Hash[8:]) | 1
	for i := uint64(0); i < HashCount; i++ {
		bit := (h1 + i*h2) % bits
		fn(int(bit/64), uint64(1)<<(bit%64))
	}
}

// Add a key to the filter.
func (f *Filter) Add(key tag.Key) {
	f.bitIndices(key, func(word int, mask uint64) {
		atomic.OrUint64(&f.words[word], mask)
	})
}

// MayContain returns false if the key was certainly never added to the
// filter.
func (f *Filter) MayContain(key tag.Key) bool {
	mayContain := true
	f.bitIndices(key, func(word int, mask uint64) {
		if atomic.LoadUint64(&f.words[word])&mask == 0 {
			mayContain = false
		}
	})
	return mayContain
}

// Merge adds all keys contained in another filter of the same size to
// this filter.
func (f *Filter) Merge(other *Filter) error {
	if len(other.words) != len(f.words) {
		return status.Errorf(codes.InvalidArgument, "Cannot merge filter of %d bytes into filter of %d bytes", len(other.words)*8, len(f.words)*8)
	}
	for i := range f.words {
		if w := atomic.LoadUint64(&other.words[i]); w != 0 {
			atomic.OrUint64(&f.words[i], w)
		}
	}
	return nil
}

// Bytes returns a snapshot of the filter, which can be converted back
// to a filter using NewFromBytes().
func (f *Filter) Bytes() []byte {
	data := make([]byte, len(f.words)*8)
	for i := range f.words {
		binary.LittleEndian.PutUint64(data[i*8:], atomic.LoadUint64(&f.words[i]))
	}
	return data
}
