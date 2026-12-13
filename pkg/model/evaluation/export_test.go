package evaluation

import (
	"crypto/sha256"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// GraphletDependenciesHashForTesting returns the dependencies hash
// under which the graphlet of a key is stored if all of its variable
// dependencies are part of the initial lookup result. It may only be
// called after the key has been evaluated, and before its results are
// uploaded.
func GraphletDependenciesHashForTesting(rc *RecursiveComputer[object.LocalReference, model_core.ReferenceMetadata], keyReference object.LocalReference) ([sha256.Size]byte, bool) {
	rc.lock.RLock()
	defer rc.lock.RUnlock()
	ks, ok := rc.keys[keyReference]
	if !ok {
		return [sha256.Size]byte{}, false
	}
	dependencies := ks.valueState.getHoistedDependencies()
	if len(dependencies) == 0 {
		return [sha256.Size]byte{}, false
	}
	return computeDependenciesHash(dependencies), true
}
