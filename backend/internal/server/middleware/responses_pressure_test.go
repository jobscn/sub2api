//go:build unit

package middleware

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResponsesAdmissionSharedPressureSample(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	g.available = func() uint64 { return 680 << 20 }
	start := make(chan struct{})
	var wg sync.WaitGroup
	var won atomic.Int64
	leases := make([]readLease, 16)
	for i := range leases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if g.room(false, 35, &leases[i]) {
				won.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 2, won.Load())
	require.EqualValues(t, 70, g.preparing.Load())
	require.True(t, g.room(true, 1, nil))
	for i := range leases {
		leases[i].FinishBodyPreparation()
		leases[i].FinishBodyPreparation()
		leases[i].release()
	}
	reclaimed(t, g)
}

func TestResponsesAdmissionPressureReleaseOnlyAfterDrain(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	g.available = func() uint64 { return 680 << 20 }
	var calls atomic.Int32
	released := make(chan struct{}, 1)
	g.releasePages = func() {
		calls.Add(1)
		released <- struct{}{}
	}
	// Unrelated pressure must not cause repeated global GC.
	g.reclaimIfIdle()
	require.Zero(t, calls.Load())
	require.True(t, g.regular.slots.TryAcquire(70))
	a := &readLease{lane: g.regular, cost: 35}
	b := &readLease{lane: g.regular, cost: 35}
	require.True(t, g.room(false, 35, a))
	require.True(t, g.room(false, 35, b))
	a.release()
	g.reclaimIfIdle()
	require.Zero(t, calls.Load())
	require.True(t, g.recentBody.Load())
	b.release()
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() { defer wg.Done(); g.reclaimIfIdle() }()
	}
	wg.Wait()
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("no pressure relief")
	}
	g.releaseMu.Lock()
	g.releaseMu.Unlock()
	require.EqualValues(t, 1, calls.Load())
	require.False(t, g.recentBody.Load())
	g.recentBody.Store(true)
	g.reclaimIfIdle()
	require.True(t, g.recentBody.Load(), "rate-limited until cooldown expires")
	reclaimed(t, g)
}

func TestResponsesAdmissionStalledQueueResumesOnReclaim(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 3*time.Second)
	var available atomic.Uint64
	available.Store(900 << 20)
	g.available = available.Load
	var assists atomic.Int32
	g.releasePages = func() {
		assists.Add(1)
		available.Store(900 << 20)
	}
	var n atomic.Int32
	// This request reaches the handler unchanged, then finishes with
	// simulated unreleased heap. Keep the declared size through settlement.
	r, _ := probeRequest(context.Background(), 35<<20)
	r.Header.Del("Content-Type")
	// Use the middleware directly so this test controls memory independently
	// of the parser and does not allocate a 35 MiB fixture.
	gin.SetMode(gin.TestMode)
	rt := gin.New()
	rt.POST("/v1/responses", g.Before, func(c *gin.Context) {
		if n.Add(1) == 1 {
			available.Store(125 << 20)
		}
		c.Status(http.StatusNoContent)
	})
	require.Equal(t, 204, waitResponse(t, runInBackground(rt, r)).Code)
	require.Zero(t, assists.Load())
	small, _ := probeRequest(context.Background(), 32768)
	require.Equal(t, 204, waitResponse(t, runInBackground(rt, small)).Code)
	require.Zero(t, assists.Load())
	next, read := probeRequest(context.Background(), 35<<20)
	ch := runInBackground(rt, next)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	require.Zero(t, read.n.Load())
	require.Equal(t, 204, waitResponse(t, ch).Code)
	require.EqualValues(t, 1, assists.Load())
	require.EqualValues(t, 3, n.Load())
	reclaimed(t, g)
}
