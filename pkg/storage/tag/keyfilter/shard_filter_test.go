package keyfilter_test

import (
	"context"
	"testing"
	"time"

	tag_pb "bonanza.build/pkg/proto/storage/tag"
	"bonanza.build/pkg/storage/object"
	"bonanza.build/pkg/storage/tag"
	"bonanza.build/pkg/storage/tag/keyfilter"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// fakeShard returns the contents of a filter from GetKeyFilter().
type fakeShard struct {
	tag_pb.ResolverClient
	filter    *keyfilter.Filter
	hashCount uint32
}

func (s *fakeShard) GetKeyFilter(ctx context.Context, in *emptypb.Empty, opts ...grpc.CallOption) (*tag_pb.KeyFilter, error) {
	return tag_pb.KeyFilter_builder{
		Bits:      s.filter.Bytes(),
		HashCount: s.hashCount,
	}.Build(), nil
}

// countingResolver reports every tag as found, counting calls.
type countingResolver struct {
	calls int
}

func (r *countingResolver) ResolveTag(ctx context.Context, namespace object.Namespace, key tag.Key, minimumTimestamp *time.Time) (tag.SignedValue, bool, error) {
	r.calls++
	return tag.SignedValue{}, true, nil
}

type nopUpdater struct{}

func (nopUpdater) UpdateTag(ctx context.Context, namespace object.Namespace, key tag.Key, value tag.SignedValue, lease []byte) error {
	return nil
}

func TestShardFilter(t *testing.T) {
	ctx := context.Background()
	var namespace object.Namespace

	t.Run("FilteringAfterRefresh", func(t *testing.T) {
		shardFilter := keyfilter.New(1024)
		stored := newKey(1)
		shardFilter.Add(stored)
		sf := keyfilter.NewShardFilter(&fakeShard{filter: shardFilter, hashCount: keyfilter.HashCount})
		base := &countingResolver{}
		resolver := keyfilter.NewFilteringResolver(base, sf)
		updater := keyfilter.NewFilteringUpdater[[]byte](nopUpdater{}, sf)

		// Before the first refresh, all lookups are forwarded.
		_, _, err := resolver.ResolveTag(ctx, namespace, newKey(2), nil)
		require.NoError(t, err)
		require.Equal(t, 1, base.calls)

		// A key written before the first refresh is retained.
		written := newKey(3)
		require.NoError(t, updater.UpdateTag(ctx, namespace, written, tag.SignedValue{}, nil))

		require.NoError(t, sf.Refresh(ctx))
		_, _, err = resolver.ResolveTag(ctx, namespace, newKey(2), nil)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Equal(t, 1, base.calls)
		for _, key := range []tag.Key{stored, written} {
			_, _, err = resolver.ResolveTag(ctx, namespace, key, nil)
			require.NoError(t, err)
		}
		require.Equal(t, 3, base.calls)

		// Keys written after the refresh are visible
		// immediately, and survive subsequent refreshes.
		later := newKey(4)
		require.NoError(t, updater.UpdateTag(ctx, namespace, later, tag.SignedValue{}, nil))
		require.NoError(t, sf.Refresh(ctx))
		require.True(t, sf.MayContain(later))
	})

	t.Run("UnsupportedHashCount", func(t *testing.T) {
		sf := keyfilter.NewShardFilter(&fakeShard{filter: keyfilter.New(1024), hashCount: 3})
		require.Equal(t, codes.FailedPrecondition, status.Code(sf.Refresh(ctx)))
		require.True(t, sf.MayContain(newKey(1)))
	})
}
