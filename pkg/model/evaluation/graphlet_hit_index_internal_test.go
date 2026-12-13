package evaluation

import (
	"crypto/sha256"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation_cache_pb "bonanza.build/pkg/proto/model/evaluation/cache"
	"bonanza.build/pkg/storage/object"

	"github.com/stretchr/testify/require"
)

func graphletHitIndexTestReference(n int) object.LocalReference {
	return object.MustNewSHA256V1LocalReference(fmt.Sprintf("%064x", n), 100, 0, 0, 0)
}

func graphletHitIndexTestHash(b byte) [sha256.Size]byte {
	var h [sha256.Size]byte
	h[0] = b
	h[sha256.Size-1] = ^b
	return h
}

type graphletHitIndexTestEntry struct {
	tagKeyHash []byte
	reference  object.LocalReference
}

// newGraphletHitIndexTestInitial constructs an initial lookup result
// containing an index of graphlet hits having the provided entries,
// stored in the provided order.
func newGraphletHitIndexTestInitial(entries []graphletHitIndexTestEntry) model_core.Message[model_evaluation_cache_pb.LookupResult_InitialView, object.LocalReference] {
	m, _ := model_core.SortAndSetReferences(model_core.MustBuildPatchedMessage(func(patcher *model_core.ReferencePatcher[model_core.NoopReferenceMetadata]) protorecord.Built[model_evaluation_cache_pb.LookupResult_InitialView] {
		hits := make([]protorecord.Built[model_evaluation_cache_pb.LookupResult_Initial_GraphletHitView], 0, len(entries))
		for _, entry := range entries {
			hits = append(
				hits,
				(&model_evaluation_cache_pb.LookupResult_Initial_GraphletHitBuilder{}).
					SetTagKeyHash(entry.tagKeyHash).
					SetLookupResultReference(patcher.AddReference(model_core.MetadataEntry[model_core.NoopReferenceMetadata]{
						LocalReference: entry.reference,
					})).
					Build(),
			)
		}
		return (&model_evaluation_cache_pb.LookupResult_InitialBuilder{}).
			SetGraphletHits(protorecord.BuildRepeatedMessage(hits...)).
			Build()
	}))
	return m.Decay()
}

func TestGetGraphletHits(t *testing.T) {
	validEntries := func(n int) []graphletHitIndexTestEntry {
		entries := make([]graphletHitIndexTestEntry, 0, n)
		for i := 0; i < n; i++ {
			h := graphletHitIndexTestHash(byte(10 * (i + 1)))
			entries = append(entries, graphletHitIndexTestEntry{
				tagKeyHash: h[:],
				reference:  graphletHitIndexTestReference(i + 1),
			})
		}
		return entries
	}

	t.Run("Empty", func(t *testing.T) {
		require.Nil(t, getGraphletHits(newGraphletHitIndexTestInitial(nil)))
	})

	t.Run("Valid", func(t *testing.T) {
		entries := validEntries(maximumGraphletHitsCount)
		hits := getGraphletHits(newGraphletHitIndexTestInitial(entries))
		require.Len(t, hits, maximumGraphletHitsCount)
		for i, hit := range hits {
			require.Equal(t, entries[i].tagKeyHash, hit.tagKeyHash[:])
			require.Equal(t, entries[i].reference, hit.lookupResultReference)
		}
	})

	t.Run("TooManyEntries", func(t *testing.T) {
		require.Nil(t, getGraphletHits(newGraphletHitIndexTestInitial(validEntries(maximumGraphletHitsCount+1))))
	})

	t.Run("InvalidTagKeyHashLength", func(t *testing.T) {
		// The invalid entry is kept in sorted order, so that
		// it can only be rejected due to its length.
		for _, length := range []int{0, sha256.Size - 1, sha256.Size + 1} {
			for i := 0; i < 3; i++ {
				entries := validEntries(3)
				entries[i].tagKeyHash = append(make([]byte, 0, length), entries[i].tagKeyHash[:min(length, sha256.Size)]...)
				for len(entries[i].tagKeyHash) < length {
					entries[i].tagKeyHash = append(entries[i].tagKeyHash, 0)
				}
				require.Nil(t, getGraphletHits(newGraphletHitIndexTestInitial(entries)), "Length %d at index %d", length, i)
			}
		}
	})

	t.Run("Unsorted", func(t *testing.T) {
		entries := validEntries(3)
		entries[0], entries[2] = entries[2], entries[0]
		require.Nil(t, getGraphletHits(newGraphletHitIndexTestInitial(entries)))
	})

	t.Run("Duplicate", func(t *testing.T) {
		entries := validEntries(3)
		entries[2].tagKeyHash = entries[1].tagKeyHash
		require.Nil(t, getGraphletHits(newGraphletHitIndexTestInitial(entries)))
	})
}

func TestFindGraphletHit(t *testing.T) {
	var hits []graphletHit[object.LocalReference]
	for i := 1; i <= 4; i++ {
		hits = append(hits, graphletHit[object.LocalReference]{
			tagKeyHash:            graphletHitIndexTestHash(byte(10 * i)),
			lookupResultReference: graphletHitIndexTestReference(i),
		})
	}

	for i, hit := range hits {
		reference, ok := findGraphletHit(hits, &hit.tagKeyHash)
		require.True(t, ok)
		require.Equal(t, graphletHitIndexTestReference(i+1), reference)
	}
	for _, b := range []byte{0, 15, 255} {
		tagKeyHash := graphletHitIndexTestHash(b)
		_, ok := findGraphletHit(hits, &tagKeyHash)
		require.False(t, ok)
	}
	tagKeyHash := graphletHitIndexTestHash(10)
	_, ok := findGraphletHit[object.LocalReference](nil, &tagKeyHash)
	require.False(t, ok)
}

func TestAddGraphletHit(t *testing.T) {
	newHit := func(b byte, n int) graphletHit[object.LocalReference] {
		return graphletHit[object.LocalReference]{
			tagKeyHash:            graphletHitIndexTestHash(b),
			lookupResultReference: graphletHitIndexTestReference(n),
		}
	}
	tagKeyHashes := func(hits []graphletHit[object.LocalReference]) []byte {
		var firstBytes []byte
		for _, hit := range hits {
			firstBytes = append(firstBytes, hit.tagKeyHash[0])
		}
		return firstBytes
	}

	t.Run("KeepsLargestTagKeyHashes", func(t *testing.T) {
		// Adding hits in any order must yield the entries
		// having the largest tag key hashes, in sorted order.
		var all []graphletHit[object.LocalReference]
		for i := 0; i < 2*maximumGraphletHitsCount; i++ {
			all = append(all, newHit(byte(10*(i+1)), i+1))
		}
		expected := slices.Clone(all[len(all)-maximumGraphletHitsCount:])
		random := rand.New(rand.NewSource(1))
		for iteration := 0; iteration < 100; iteration++ {
			order := slices.Clone(all)
			random.Shuffle(len(order), func(i, j int) {
				order[i], order[j] = order[j], order[i]
			})
			var hits []graphletHit[object.LocalReference]
			for _, hit := range order {
				hits, _ = addGraphletHit(hits, hit)
				require.LessOrEqual(t, len(hits), maximumGraphletHitsCount)
			}
			require.Equal(t, expected, hits, "Order %v", tagKeyHashes(order))
		}
	})

	t.Run("FullAndSmallest", func(t *testing.T) {
		var hits []graphletHit[object.LocalReference]
		for i := 0; i < maximumGraphletHitsCount; i++ {
			hits, _ = addGraphletHit(hits, newHit(byte(10*(i+1)), i+1))
		}
		merged, changed := addGraphletHit(hits, newHit(5, 100))
		require.False(t, changed)
		require.Equal(t, hits, merged)
	})

	t.Run("FullAndLarger", func(t *testing.T) {
		var hits []graphletHit[object.LocalReference]
		for i := 0; i < maximumGraphletHitsCount; i++ {
			hits, _ = addGraphletHit(hits, newHit(byte(10*(i+1)), i+1))
		}
		original := slices.Clone(hits)
		merged, changed := addGraphletHit(hits, newHit(15, 100))
		require.True(t, changed)
		require.Equal(t, []byte{15, 20, 30, 40, 50, 60, 70, 80}, tagKeyHashes(merged))
		// The existing index must not be modified.
		require.Equal(t, original, hits)
	})

	t.Run("SameReference", func(t *testing.T) {
		hits, changed := addGraphletHit(nil, newHit(10, 1))
		require.True(t, changed)
		merged, changed := addGraphletHit(hits, newHit(10, 1))
		require.False(t, changed)
		require.Equal(t, hits, merged)
	})

	t.Run("DifferentReference", func(t *testing.T) {
		hits, _ := addGraphletHit(nil, newHit(10, 1))
		hits, _ = addGraphletHit(hits, newHit(20, 2))
		original := slices.Clone(hits)
		merged, changed := addGraphletHit(hits, newHit(10, 3))
		require.True(t, changed)
		require.Equal(t, []graphletHit[object.LocalReference]{newHit(10, 3), newHit(20, 2)}, merged)
		require.Equal(t, original, hits)
	})
}
