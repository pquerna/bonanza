package local

import (
	"crypto/ed25519"
	"crypto/sha256"

	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/keyfilter"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
)

type filteringTagRecordArrayFactory struct {
	lossymap.RecordArrayFactory[tag.Key, ValueWithLease, struct{}]
	filter *keyfilter.Filter
}

// NewFilteringTagRecordArrayFactory creates a decorator for
// TagRecordArrayFactory that adds the keys of all tags stored in the
// record array to a Bloom filter. Keys of tags that are already present
// in a record array backed by a block device are added when the record
// array is created.
//
// The filter may contain keys of tags that have since been overwritten
// or that are invalid. This only causes false positives, which are
// harmless, as lookups of such tags are simply forwarded to storage.
func NewFilteringTagRecordArrayFactory(base lossymap.RecordArrayFactory[tag.Key, ValueWithLease, struct{}], filter *keyfilter.Filter) lossymap.RecordArrayFactory[tag.Key, ValueWithLease, struct{}] {
	return &filteringTagRecordArrayFactory{
		RecordArrayFactory: base,
		filter:             filter,
	}
}

func (f *filteringTagRecordArrayFactory) NewInMemoryRecordArray(entries int) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return &filteringTagRecordArray{
		RecordArray: f.RecordArrayFactory.NewInMemoryRecordArray(entries),
		filter:      f.filter,
	}
}

func (f *filteringTagRecordArrayFactory) NewBlockDeviceBackedRecordArray(blockDevice blockdevice.BlockDevice) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	addKeysFromBlockDevice(blockDevice, f.filter)
	return &filteringTagRecordArray{
		RecordArray: f.RecordArrayFactory.NewBlockDeviceBackedRecordArray(blockDevice),
		filter:      f.filter,
	}
}

// addKeysFromBlockDevice adds the keys of all non-empty records stored
// on a block device to a filter. Records are read in large chunks, and
// their signatures are not validated, as false positives are harmless.
func addKeysFromBlockDevice(blockDevice blockdevice.BlockDevice, filter *keyfilter.Filter) {
	const recordsPerChunk = 4096
	buf := make([]byte, recordsPerChunk*blockDeviceBackedReferenceTagRecordSize)
	for offset := int64(0); ; offset += int64(len(buf)) {
		n, err := blockDevice.ReadAt(buf, offset)
		for i := 0; i+blockDeviceBackedReferenceTagRecordSize <= n; i += blockDeviceBackedReferenceTagRecordSize {
			record := buf[i : i+blockDeviceBackedReferenceTagRecordSize]
			key := tag.Key{
				SignaturePublicKey: *(*[ed25519.PublicKeySize]byte)(record),
				Hash:               *(*[sha256.Size]byte)(record[ed25519.PublicKeySize:]),
			}
			if key != (tag.Key{}) {
				filter.Add(key)
			}
		}
		if err != nil || n < len(buf) {
			// Reached the end of the block device (io.EOF),
			// or the block device can't be read. In the
			// latter case, reading records fails as well, so
			// there is nothing to add to the filter.
			return
		}
	}
}

type filteringTagRecordArray struct {
	lossymap.RecordArray[tag.Key, ValueWithLease, struct{}]
	filter *keyfilter.Filter
}

func (ra *filteringTagRecordArray) Put(index uint64, record lossymap.Record[tag.Key, ValueWithLease], expirationData struct{}) error {
	ra.filter.Add(record.RecordKey.Key)
	return ra.RecordArray.Put(index, record, expirationData)
}
