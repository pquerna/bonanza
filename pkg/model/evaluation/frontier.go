package evaluation

import (
	"crypto/sha256"
	"slices"

	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/storage/object"
)

// PROTOTYPE: the global frontier set ("G" in frontier-set.md).
//
// Frontier is a set of key types, grouped into tiers, that are never
// nested into the graphlets of their parents, and through which the
// graphlets of their parents are never settled. Parents depend on keys
// of these types only through their key and value, as is the case for
// keys that are overridden.
//
// As this affects the shape of every graphlet that is written to the
// cache, the set is identified by a hash that is part of
// ActionTagKeyData. Builders using different sets don't share cache
// entries.
//
// Keys of these types may also have deep entries: cache entries keyed
// by the values of a cut far below the key, as opposed to the values of
// their hoisted dependencies. The cut of a key for a stop set is the
// set of nearest keys below it whose tiers are part of the stop set,
// or that are overridden (see stopsAt()). Stop sets are identified in
// the tag keys of deep entries, not in ActionTagKeyData, so that they
// can be changed without invalidating other entries.
//
// Which deep entries a key has only depends on the type of the key,
// not on whether it is requested, so that what is stored only depends
// on the keys and values involved.
type Frontier struct {
	tiers    []FrontierTier
	keyTypes map[string]int
	hash     [sha256.Size]byte

	// For every tier, the stop sets of the deep entries of keys in
	// that tier, ordered from coarse to fine, or nil if keys in
	// that tier have no deep entries.
	tierStopSets [][]*StopSet
}

// FrontierTier describes a tier of a Frontier: a group of key types
// that sit at a similar depth of the build graph (e.g., loading or
// analysis).
type FrontierTier struct {
	Name     string
	KeyTypes []string

	// Stop sets of the deep entries of keys of this tier, ordered
	// from coarse to fine. Each stop set is a list of names of
	// tiers. The empty stop set yields an entry keyed by the
	// values of all overridden keys (e.g., a whole-build entry).
	DeepStopSets [][]string
}

// StopSet is a set of tiers of a Frontier at which the cut of a deep
// entry stops. Overridden keys are part of every stop set, so the
// empty stop set yields the overridden keys.
type StopSet struct {
	name  string
	tiers uint64
	hash  [sha256.Size]byte
}

// isEmpty returns whether the stop set only contains the overridden
// keys. The cut of a key for this stop set is then approximated by the
// set of all overridden keys, so that no list of keys needs to be
// stored.
func (s *StopSet) isEmpty() bool {
	return s.tiers == 0
}

// containsTier returns whether keys of a given tier are part of the
// stop set.
func (s *StopSet) containsTier(tier int8) bool {
	return tier >= 0 && s.tiers&(1<<tier) != 0
}

// isSubsetOf returns whether all tiers in the stop set are also part
// of another stop set.
func (s *StopSet) isSubsetOf(other *StopSet) bool {
	return s.tiers&^other.tiers == 0
}

// NewFrontier creates a Frontier, consisting of a list of tiers.
func NewFrontier(tiers []FrontierTier) *Frontier {
	f := &Frontier{
		tiers:    tiers,
		keyTypes: map[string]int{},
	}
	if len(tiers) > 64 {
		panic("too many tiers")
	}

	// Identify the set of key types that are never nested. Tiers
	// are not part of this, as they don't affect the shape of
	// graphlets.
	var allKeyTypes []string
	for i, tier := range tiers {
		for _, keyType := range tier.KeyTypes {
			if _, ok := f.keyTypes[keyType]; ok {
				panic("key type " + keyType + " is part of multiple tiers")
			}
			f.keyTypes[keyType] = i
			allKeyTypes = append(allKeyTypes, keyType)
		}
	}
	slices.Sort(allKeyTypes)
	hasher := sha256.New()
	hasher.Write([]byte("never nested key types\x00"))
	for _, keyType := range allKeyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	copy(f.hash[:], hasher.Sum(nil))

	// Stop sets having the same tiers are represented by the same
	// StopSet. Cuts are cached per StopSet, so that the cuts of
	// keys in one tier can be reused by keys in other tiers.
	stopSets := map[uint64]*StopSet{}
	f.tierStopSets = make([][]*StopSet, len(tiers))
	for i, tier := range tiers {
		for _, tierNames := range tier.DeepStopSets {
			s := f.newStopSet(tierNames)
			if existing, ok := stopSets[s.tiers]; ok {
				s = existing
			} else {
				stopSets[s.tiers] = s
			}
			if n := len(f.tierStopSets[i]); n > 0 && (s == f.tierStopSets[i][n-1] || !f.tierStopSets[i][n-1].isSubsetOf(s)) {
				panic("stop sets of tier " + tier.Name + " are not ordered from coarse to fine")
			}
			f.tierStopSets[i] = append(f.tierStopSets[i], s)
		}
	}
	return f
}

// stopsAt returns whether the walk of a cut for a given stop set
// stops at a key of a given tier, meaning that the key is part of the
// cut.
//
// This is the case if the tier is part of the stop set. It is also the
// case if keys of the tier have deep entries, and the stop set is not
// contained in the coarsest of those. Such a key may have been obtained
// through a deep entry for that coarsest stop set, in which case the
// keys between it and its cut have not been evaluated, and the walk
// cannot continue below it. Stopping at it regardless of how its value
// was obtained makes cuts independent of which entries yielded a hit.
func (f *Frontier) stopsAt(stopSet *StopSet, tier int8) bool {
	if tier < 0 {
		return false
	}
	if stopSet.containsTier(tier) {
		return true
	}
	tierStopSets := f.tierStopSets[tier]
	return len(tierStopSets) > 0 && !stopSet.isSubsetOf(tierStopSets[0])
}

func (f *Frontier) newStopSet(tierNames []string) *StopSet {
	s := &StopSet{}
	for _, tierName := range tierNames {
		i := slices.IndexFunc(f.tiers, func(t FrontierTier) bool { return t.Name == tierName })
		if i < 0 {
			panic("unknown tier " + tierName)
		}
		s.tiers |= 1 << i
	}

	// Identify the stop set by the key types it contains, so that
	// its identity does not depend on how tiers are named or
	// numbered.
	var keyTypes []string
	for i, tier := range f.tiers {
		if s.tiers&(1<<i) != 0 {
			keyTypes = append(keyTypes, tier.KeyTypes...)
			if s.name != "" {
				s.name += "+"
			}
			s.name += tier.Name
		}
	}
	if s.name == "" {
		s.name = "overrides"
	}
	slices.Sort(keyTypes)
	hasher := sha256.New()
	hasher.Write([]byte("stop set\x00"))
	for _, keyType := range keyTypes {
		hasher.Write([]byte(keyType))
		hasher.Write([]byte{0})
	}
	copy(s.hash[:], hasher.Sum(nil))
	return s
}

// GetNeverNestedKeyTypesHash returns a hash of the key types that are
// never nested. This needs to be part of ActionTagKeyData, as it
// affects the shape of graphlets. Nil is returned if no frontier is
// used, so that the tag keys remain identical to the ones of builders
// without a frontier.
func (f *Frontier) GetNeverNestedKeyTypesHash() []byte {
	if f == nil {
		return nil
	}
	return f.hash[:]
}

// getTier returns the tier of a key type, or -1 if keys of the type
// are not part of the frontier.
func (f *Frontier) getTier(keyTypeName string) int8 {
	if f == nil {
		return -1
	}
	if tier, ok := f.keyTypes[keyTypeName]; ok {
		return int8(tier)
	}
	return -1
}

// SetFrontier sets the frontier that is used by the RecursiveComputer.
// It must be called before any keys are created.
func (rc *RecursiveComputer[TReference, TMetadata]) SetFrontier(frontier *Frontier) {
	rc.lock.Lock()
	defer rc.lock.Unlock()
	if len(rc.keys) > 0 {
		panic("frontier must be set before keys are created")
	}
	rc.frontier = frontier
	if frontier != nil {
		registerFrontierMetrics()
	}
}

// frontierKeyState contains the properties of a key that pertain to
// the frontier.
type frontierKeyState[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	// Deep entries of the key, per stop set, that have been
	// written or obtained through a hit. Walks of parents continue
	// from their cuts, and deep entries of parents refer to them
	// (fanout-design-review.md, D6). Only keys having deep entries
	// have them. Protected by the RecursiveComputer's lock.
	deepEntries map[*StopSet]deepEntry[TReference, TMetadata]

	// The tier of the key's type, or -1 if the key's type is not
	// part of the frontier.
	tier int8
}

// isNeverNested returns whether the key's type is part of the
// frontier, meaning that it must never be nested into the graphlets
// of its parents.
func (fks *frontierKeyState[TReference, TMetadata]) isNeverNested() bool {
	return fks.tier >= 0
}

// FrontierProvider may be implemented by a ComputerFactory to provide
// the Frontier that is used for computers that it creates.
type FrontierProvider interface {
	GetFrontier() *Frontier
}
