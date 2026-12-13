package keyfilter_test

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/keyfilter"

	"github.com/stretchr/testify/require"
)

func newKey(i int) tag.Key {
	var key tag.Key
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(i))
	key.Hash = sha256.Sum256(b[:])
	key.SignaturePublicKey[0] = 1
	return key
}

func TestFilter(t *testing.T) {
	t.Run("NoFalseNegatives", func(t *testing.T) {
		f := keyfilter.New(1 << 16)
		for i := range 10000 {
			f.Add(newKey(i))
		}
		for i := range 10000 {
			require.True(t, f.MayContain(newKey(i)))
		}
	})

	t.Run("FalsePositiveRate", func(t *testing.T) {
		// At about 50 bits per key, false positives should be
		// rare.
		f := keyfilter.New(1 << 16)
		for i := range 10000 {
			f.Add(newKey(i))
		}
		falsePositives := 0
		for i := 10000; i < 110000; i++ {
			if f.MayContain(newKey(i)) {
				falsePositives++
			}
		}
		require.Less(t, falsePositives, 100)
	})

	t.Run("BytesAndMerge", func(t *testing.T) {
		a := keyfilter.New(1024)
		a.Add(newKey(1))
		b, err := keyfilter.NewFromBytes(a.Bytes())
		require.NoError(t, err)
		require.True(t, b.MayContain(newKey(1)))

		c := keyfilter.New(1024)
		c.Add(newKey(2))
		require.NoError(t, b.Merge(c))
		require.True(t, b.MayContain(newKey(1)))
		require.True(t, b.MayContain(newKey(2)))

		require.Error(t, b.Merge(keyfilter.New(2048)))
		_, err = keyfilter.NewFromBytes([]byte("odd"))
		require.Error(t, err)
	})
}
