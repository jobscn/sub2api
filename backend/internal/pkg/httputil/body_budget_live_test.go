//go:build unit

package httputil

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequestBodyMemoryLiveResizePreservesCharges(t *testing.T) {
	b := NewBodyMemoryBudget(2048)
	ctx, release := WithRequestBodyMemoryBudget(t.Context(), b)
	require.NoError(t, ReserveRequestBodyMemory(ctx, 1600))
	b.SetLimit(1024)
	n, used := b.Usage()
	require.EqualValues(t, 1024, n)
	require.EqualValues(t, 1600, used)
	require.ErrorIs(t, ReserveRequestBodyMemory(ctx, 1), ErrRequestBodyMemoryBudget)
	b.SetLimit(2048)
	require.NoError(t, ReserveRequestBodyMemory(ctx, 448))
	b.SetLimit(0)
	require.NoError(t, ReserveRequestBodyMemory(ctx, 1))
	release()
	_, used = b.Usage()
	require.Zero(t, used)
}

func TestRequestBodyMemoryLiveResizeRace(t *testing.T) {
	b := NewBodyMemoryBudget(4096)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 50 {
				if i%5 == 0 {
					b.SetLimit(int64(k%4) * 2048)
					continue
				}
				ctx, release := WithRequestBodyMemoryBudget(t.Context(), b)
				if err := ReserveRequestBodyMemory(ctx, 100); err == nil {
					ReleaseRequestBodyMemory(ctx, 100)
				}
				release()
			}
		}()
	}
	wg.Wait()
	_, used := b.Usage()
	require.Zero(t, used)
}
