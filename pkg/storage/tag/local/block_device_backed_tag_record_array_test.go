package local_test

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/stretchr/testify/require"
)

func TestBlockDeviceBackedTagRecordArray(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
		Hash:               [...]byte{1, 31: 0},
	}
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", 100, 0, 0, 0),
		Timestamp: time.Unix(1000, 0),
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	unsignedValue := tag.SignedValue{Value: value}

	recordSize := tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize()
	require.Equal(t, 193, recordSize)
	for _, verifySignaturesOnRead := range []bool{true, false} {
		file, err := os.Create(filepath.Join(t.TempDir(), "tags"))
		require.NoError(t, err)
		t.Cleanup(func() { file.Close() })
		require.NoError(t, file.Truncate(int64(4*recordSize)))
		recordArray := tag_local.NewTagRecordArrayFactory(verifySignaturesOnRead, true).NewBlockDeviceBackedRecordArray(file)

		// Records that were never written must be invalid.
		_, err = recordArray.Get(0, struct{}{})
		require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)

		// Records can be read back.
		record := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
			RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 3},
			Value:     tag_local.ValueWithLease{SignedValue: signedValue, Lease: 123},
		}
		require.NoError(t, recordArray.Put(1, record, struct{}{}))
		readRecord, err := recordArray.Get(1, struct{}{})
		require.NoError(t, err)
		require.Equal(t, record, readRecord)

		// Corruption of any byte, including the lease and the
		// hash table probing attempt that are not covered by
		// the signature, is detected by the checksum, even if
		// signatures are not verified.
		for offset := 0; offset < recordSize; offset++ {
			var b [1]byte
			_, err = file.ReadAt(b[:], int64(recordSize+offset))
			require.NoError(t, err)
			_, err = file.WriteAt([]byte{b[0] ^ 0x01}, int64(recordSize+offset))
			require.NoError(t, err)
			_, err = recordArray.Get(1, struct{}{})
			require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err, "offset %d", offset)
			_, err = file.WriteAt(b[:], int64(recordSize+offset))
			require.NoError(t, err)
		}
		readRecord, err = recordArray.Get(1, struct{}{})
		require.NoError(t, err)
		require.Equal(t, record, readRecord)

		// A record holding an invalid signature is only
		// rejected if signatures are verified upon reading.
		// Callers are expected to verify signatures before
		// writing.
		record.Value.SignedValue = unsignedValue
		require.NoError(t, recordArray.Put(2, record, struct{}{}))
		readRecord, err = recordArray.Get(2, struct{}{})
		if verifySignaturesOnRead {
			require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, record, readRecord)
		}
	}
}

func TestBlockDeviceBackedTagRecordArrayUnverifiedRecords(t *testing.T) {
	// Records written by a storage shard that does not verify
	// signatures before writing must not be trusted by a storage
	// shard that only trusts records that were verified before
	// they were written. This happens when the same block device
	// is used in different modes over time.
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key := tag.Key{
		SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(publicKey),
		Hash:               [...]byte{1, 31: 0},
	}
	value := tag.Value{
		Reference: object.MustNewSHA256V1LocalReference("185f8db32271fe25f561a6fc938b2e264306ec304eda518007d1764826381969", 100, 0, 0, 0),
		Timestamp: time.Unix(1000, 0),
	}
	signedValue, err := value.Sign(privateKey, key.Hash)
	require.NoError(t, err)
	forgedValue := tag.SignedValue{Value: tag.Value{
		Reference: value.Reference,
		Timestamp: time.Date(2200, 1, 1, 0, 0, 0, 0, time.Local),
	}}
	validRecord := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 1},
		Value:     tag_local.ValueWithLease{SignedValue: signedValue, Lease: 123},
	}
	forgedRecord := lossymap.Record[tag.Key, tag_local.ValueWithLease]{
		RecordKey: lossymap.RecordKey[tag.Key]{Key: key, Attempt: 1},
		Value:     tag_local.ValueWithLease{SignedValue: forgedValue, Lease: 123},
	}

	recordSize := tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize()
	file, err := os.Create(filepath.Join(t.TempDir(), "tags"))
	require.NoError(t, err)
	t.Cleanup(func() { file.Close() })
	require.NoError(t, file.Truncate(int64(2*recordSize)))

	// Write records without verifying them.
	clientOnly := tag_local.NewTagRecordArrayFactory(false, false).NewBlockDeviceBackedRecordArray(file)
	require.NoError(t, clientOnly.Put(0, validRecord, struct{}{}))
	require.NoError(t, clientOnly.Put(1, forgedRecord, struct{}{}))

	// A storage shard that does not verify signatures at all
	// trusts them.
	readRecord, err := clientOnly.Get(1, struct{}{})
	require.NoError(t, err)
	require.Equal(t, forgedRecord, readRecord)

	// Storage shards that verify signatures before writing must
	// verify these records upon reading, regardless of whether
	// they verify the records they wrote themselves.
	for _, verifySignaturesOnRead := range []bool{true, false} {
		recordArray := tag_local.NewTagRecordArrayFactory(verifySignaturesOnRead, true).NewBlockDeviceBackedRecordArray(file)
		readRecord, err := recordArray.Get(0, struct{}{})
		require.NoError(t, err)
		require.Equal(t, validRecord, readRecord)
		_, err = recordArray.Get(1, struct{}{})
		require.Equal(t, lossymap.ErrRecordInvalidOrExpired, err)
	}
}
