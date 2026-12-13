package local

import (
	"bonanza.build/pkg/storage/tag"

	"github.com/buildbarn/bb-storage/pkg/blockdevice"
	"github.com/buildbarn/bb-storage/pkg/lossymap"
)

type tagRecordArrayFactory struct {
	verifySignaturesOnRead bool
}

// TagRecordArrayFactory is capable of creating backing stores for Tag
// Store. These backing stores can either reside in memory or on
// disk. Signatures of values are verified every time a record is read
// from disk.
var TagRecordArrayFactory = NewTagRecordArrayFactory( /* verifySignaturesOnRead = */ true)

// NewTagRecordArrayFactory creates a factory for backing stores for Tag
// Store, for which it can be configured whether signatures of values
// are verified every time a record is read from disk. See
// NewBlockDeviceBackedReferenceTagRecordArray for details.
func NewTagRecordArrayFactory(verifySignaturesOnRead bool) lossymap.RecordArrayFactory[tag.Key, ValueWithLease, struct{}] {
	return tagRecordArrayFactory{
		verifySignaturesOnRead: verifySignaturesOnRead,
	}
}

func (tagRecordArrayFactory) GetBlockDeviceBackedRecordSize() int {
	return blockDeviceBackedReferenceTagRecordSize
}

func (tagRecordArrayFactory) NewInMemoryRecordArray(entries int) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return lossymap.NewSimpleRecordArray[tag.Key, ValueWithLease](entries)
}

func (f tagRecordArrayFactory) NewBlockDeviceBackedRecordArray(blockDevice blockdevice.BlockDevice) lossymap.RecordArray[tag.Key, ValueWithLease, struct{}] {
	return NewBlockDeviceBackedReferenceTagRecordArray(blockDevice, f.verifySignaturesOnRead)
}
