package local_test

import (
	"io"
	"testing"

	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/keyfilter"
	tag_local "bonanza.build/pkg/storage/tag/local"

	"github.com/buildbarn/bb-storage/pkg/lossymap"
	"github.com/stretchr/testify/require"
)

// memoryBlockDevice is a block device backed by a byte slice.
type memoryBlockDevice []byte

func (d memoryBlockDevice) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(d)) {
		return 0, io.EOF
	}
	n := copy(p, d[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (d memoryBlockDevice) WriteAt(p []byte, off int64) (int, error) {
	return copy(d[off:], p), nil
}

func (memoryBlockDevice) Sync() error  { return nil }
func (memoryBlockDevice) Close() error { return nil }

func TestFilteringTagRecordArrayFactory(t *testing.T) {
	t.Run("ExistingRecords", func(t *testing.T) {
		// Keys of tags that are already stored on the block
		// device are added to the filter at startup. Empty
		// records are not.
		recordSize := tag_local.TagRecordArrayFactory.GetBlockDeviceBackedRecordSize()
		device := make(memoryBlockDevice, 10000*recordSize)
		key := tag.Key{Hash: [...]byte{1, 2, 3, 31: 0}}
		key.SignaturePublicKey[0] = 4
		copy(device[9999*recordSize:], key.SignaturePublicKey[:])
		copy(device[9999*recordSize+len(key.SignaturePublicKey):], key.Hash[:])

		filter := keyfilter.New(1024)
		tag_local.NewFilteringTagRecordArrayFactory(tag_local.TagRecordArrayFactory, filter).NewBlockDeviceBackedRecordArray(device)
		require.True(t, filter.MayContain(key))
		require.False(t, filter.MayContain(tag.Key{}))
	})

	t.Run("Put", func(t *testing.T) {
		// Keys of tags that are stored afterwards are added
		// as well.
		filter := keyfilter.New(1024)
		recordArray := tag_local.NewFilteringTagRecordArrayFactory(tag_local.TagRecordArrayFactory, filter).NewInMemoryRecordArray(16)
		key := tag.Key{Hash: [...]byte{5, 31: 0}}
		require.False(t, filter.MayContain(key))
		require.NoError(t, recordArray.Put(3, lossymap.Record[tag.Key, tag_local.ValueWithLease]{
			RecordKey: lossymap.RecordKey[tag.Key]{Key: key},
		}, struct{}{}))
		require.True(t, filter.MayContain(key))
	})
}
