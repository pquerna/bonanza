package tag

import (
	"context"
	"testing"
	"time"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestServeOperationStreamBoundsUnsentResults(t *testing.T) {
	originalMaximum := MaximumConcurrentOperationsPerStream
	MaximumConcurrentOperationsPerStream = 4
	defer func() { MaximumConcurrentOperationsPerStream = originalMaximum }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A client that keeps sending operations, but never reads any
	// results. Operations complete immediately, so the number of
	// operations in progress never reaches the limit. Results that
	// cannot be sent must still count towards it, as they would
	// otherwise be buffered without bound.
	requests := make(chan int)
	done := make(chan error, 1)
	go func() {
		done <- serveOperationStream(
			ctx,
			func() (int, error) {
				select {
				case request := <-requests:
					return request, nil
				case <-ctx.Done():
					return 0, util.StatusFromContext(ctx)
				}
			},
			func([]int) error {
				<-ctx.Done()
				return util.StatusFromContext(ctx)
			},
			func(request int) ([]int, []int) { return []int{request}, nil },
			func(operation int) (time.Duration, bool) { return 0, false },
			func(ctx context.Context, operation int) int { return operation },
		)
	}()

	// The server reads one more message than the limit, as it can
	// only determine that it has to wait after receiving it.
	for i := 0; i <= MaximumConcurrentOperationsPerStream; i++ {
		select {
		case requests <- i:
		case <-time.After(10 * time.Second):
			t.Fatalf("Server did not read operation %d", i)
		}
	}
	select {
	case requests <- MaximumConcurrentOperationsPerStream + 1:
		t.Fatal("Server kept reading operations, even though the client does not read results")
	case <-time.After(100 * time.Millisecond):
	}

	cancel()
	require.Error(t, <-done)
}
