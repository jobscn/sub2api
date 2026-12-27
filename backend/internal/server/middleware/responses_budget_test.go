//go:build unit

package middleware

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResponsesAdmissionChargesWholeBodyBeforeRead(t *testing.T) {
	for _, tt := range []struct {
		body, available int64
		status          int
	}{
		{224, 680, 503}, {256, 1088, 503}, {257, 1800, 413}, {256, 1750, 204}, {96, 1088, 204},
	} {
		g := NewReadGate(128, 8, 16, 8, 0)
		g.maxBodyBytes = 256 << 20
		g.available = func() uint64 { return uint64(tt.available << 20) }
		rt := gateEngine(g, func(c *gin.Context) { c.Status(204) })
		q, rd := probeRequest(t.Context(), tt.body<<20)
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, q)
		require.Equal(t, tt.status, w.Code)
		if tt.status != 204 {
			require.Zero(t, rd.n.Load())
		}
		if tt.status == 503 {
			require.Equal(t, "1", w.Header().Get("Retry-After"))
		}
		reclaimed(t, g)
	}
}

func TestResponsesAdmissionHugeWaitDoesNotOccupyLane(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Minute)
	g.available = func() uint64 { return 740 << 20 }
	rt := gateEngine(g, func(c *gin.Context) { c.Status(204) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	giant, read := probeRequest(ctx, 256<<20)
	wait := runInBackground(rt, giant)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	_, n := g.regular.slots.snapshot()
	require.Zero(t, n)
	for _, size := range []int64{32 << 10, 4 << 20, 64 << 20} {
		req, _ := probeRequest(t.Context(), size)
		require.Equal(t, 204, waitResponse(t, runInBackground(rt, req)).Code)
	}
	require.Zero(t, read.n.Load())
	cancel()
	require.Equal(t, 499, waitResponse(t, wait).Code)
	reclaimed(t, g)
}

func TestResponsesAdmissionNoCutoffOnChunkGrowth(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	g.available = func() uint64 { return 1088 << 20 }
	require.True(t, g.regular.slots.TryAcquire(128))
	lease := &readLease{lane: g.regular, cost: 128}
	require.True(t, g.room(false, 128, lease))
	r := growingRead{ReadCloser: io.NopCloser(bytes.NewReader([]byte{0x42})), seen: 160 << 20, lease: lease}
	_, err := r.Read(make([]byte, 1))
	require.ErrorIs(t, err, hu.ErrRequestBodyMemoryBudget)
	require.EqualValues(t, 128, g.preparing.Load())
	lease.release()
	reclaimed(t, g)
}

func TestResponsesAdmissionSmallConcurrencyWithinSameBudget(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 3*time.Second)
	require.True(t, g.regular.slots.TryAcquire(128))
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var n atomic.Int64
	rt := gateEngine(g, func(c *gin.Context) { n.Add(1); <-release; c.Status(204) })
	var pending []<-chan *httptest.ResponseRecorder
	for range 64 {
		request, _ := probeRequest(t.Context(), 32<<10)
		pending = append(pending, runInBackground(rt, request))
	}
	require.Eventually(t, func() bool { return n.Load() == 64 }, 2*time.Second, time.Millisecond)
	_, used := g.small.slots.snapshot()
	require.EqualValues(t, 8*smallUnitsPerMiB, used)
	require.Zero(t, waitCount(g.small))
	unblock()
	for _, ch := range pending {
		require.Equal(t, 204, waitResponse(t, ch).Code)
	}
	g.regular.slots.Release(128)
	reclaimed(t, g)
}

func TestResponsesAdmissionResizeInUseAndWaiters(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 5*time.Second)
	g.buffer = hu.NewBodyMemoryBudget(256 << 20)
	g.baseBudget = 128
	g.bufferBytes = 256 << 20
	g.SetResponsesBudget(service.ResponsesBudgetOptions{})
	require.True(t, g.regular.slots.TryAcquire(84))
	g.SetResponsesBudget(service.ResponsesBudgetOptions{BudgetMiB: 64, BufferMiB: 128})
	require.False(t, g.regular.slots.TryAcquire(1))
	state := g.ResponsesBudgetStats()
	require.EqualValues(t, 84, state.UsedMiB)
	require.EqualValues(t, 64, state.EffectiveMiB)
	require.EqualValues(t, 128<<20, state.BufferLimitBytes)
	rt := gateEngine(g, func(c *gin.Context) { c.Status(204) })
	q, _ := probeRequest(t.Context(), 36<<20)
	ch := runInBackground(rt, q)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	g.SetResponsesBudget(service.ResponsesBudgetOptions{})
	require.Equal(t, http.StatusNoContent, waitResponse(t, ch).Code)
	_, n := g.regular.slots.snapshot()
	require.EqualValues(t, 84, n)
	g.regular.slots.Release(84)
	reclaimed(t, g)
}

func TestResponsesAdmissionResizeAndCancelRace(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	g.buffer = hu.NewBodyMemoryBudget(64 << 20)
	var wg sync.WaitGroup
	for k := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				if k%6 == 0 {
					g.SetResponsesBudget(service.ResponsesBudgetOptions{BudgetMiB: 8 + int64(i%5)*24, BufferMiB: 32})
					_ = g.ResponsesBudgetStats()
					continue
				}
				ctx, cancel := context.WithCancel(t.Context())
				if i%7 == 0 {
					cancel()
				}
				n := int64(1 + (k*i)%136)
				if g.regular.slots.Acquire(ctx, n) == nil {
					g.regular.slots.Release(n)
				}
				cancel()
			}
		}()
	}
	wg.Wait()
	reclaimed(t, g)
}

func TestResponsesBudgetRollingWindow(t *testing.T) {
	var u admissionUsage
	now := int64(123)
	old, free := int64(50), int64(1040)
	u.record(now-10, 256, time.Minute, overloadQueue, &old)
	for range 19 {
		u.record(now-1, 32, 0, "", &free)
	}
	u.record(now, 128, 275*time.Millisecond, overloadTimeout, &free)
	s := service.ResponsesBudgetStats{}
	u.fill(now, &s)
	require.EqualValues(t, 20, s.Requests)
	require.EqualValues(t, 1, s.Queued)
	require.EqualValues(t, 1, s.Rejected)
	require.EqualValues(t, 1, s.TimedOut)
	require.Zero(t, s.QueueFull)
	require.EqualValues(t, 275, s.MaxWaitMs)
	require.EqualValues(t, 32, s.P95WeightMiB)
	require.EqualValues(t, 1040, *s.LowMiB)
}

func TestResponsesBudgetRecommendation(t *testing.T) {
	for _, tt := range []struct {
		free, low, cap, want int64
		reason               string
	}{
		{1088, 850, 1024, 128, "capacity"}, {680, 510, 1024, 88, "available"}, {1088, 100, 1024, 96, "pressure"},
		{1088, 870, 56, 56, "buffer"}, {144, 130, 1024, 0, "low"},
	} {
		s := service.ResponsesBudgetStats{AvailableMiB: &tt.free, LowMiB: &tt.low, CapacityMiB: 1931, EffectiveMiB: 128, BufferLimitBytes: tt.cap << 20}
		recommendBudget(&s)
		require.Equal(t, tt.want, s.RecommendedMiB)
		require.Equal(t, tt.reason, s.Recommendation)
	}
	empty := service.ResponsesBudgetStats{}
	recommendBudget(&empty)
	require.Equal(t, "unknown", empty.Recommendation)
}

func TestResponsesAdmissionRejectsAreLocalOnly(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 0)
	g.available = func() uint64 { return 680 << 20 }
	rt := gateEngine(g, func(c *gin.Context) { c.Status(503) })
	for _, size := range []int64{224 << 20, 32768} {
		q, _ := probeRequest(t.Context(), size)
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, q)
		require.Equal(t, 503, w.Code)
	}
	s := g.ResponsesBudgetStats()
	require.EqualValues(t, 2, s.Requests)
	require.EqualValues(t, 1, s.Rejected)
}

func TestResponsesAdmissionRetiringWorkerProtectsOnlyRegularLane(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 2*time.Second)
	g.baseBudget = 128
	g.hostMiB = 1931
	g.SetResponsesBudget(service.ResponsesBudgetOptions{})
	g.available = func() uint64 { return 680 << 20 }
	var reserve atomic.Uint64
	reserve.Store(600 << 20)
	g.retiring = reserve.Load
	state := g.ResponsesBudgetStats()
	require.EqualValues(t, 600, state.RetiringReserveMiB)
	require.Zero(t, state.RecommendedMiB)
	rt := gateEngine(g, func(c *gin.Context) { c.Status(204) })
	r, rd := probeRequest(t.Context(), 44<<20)
	big := runInBackground(rt, r)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	small, _ := probeRequest(t.Context(), 32<<10)
	require.Equal(t, 204, waitResponse(t, runInBackground(rt, small)).Code)
	require.Zero(t, rd.n.Load())
	reserve.Store(0)
	require.Equal(t, 204, waitResponse(t, big).Code)
	require.EqualValues(t, 88, g.ResponsesBudgetStats().RecommendedMiB)
	reclaimed(t, g)
}

func TestResponsesAdmissionExtraWaitingBoundedAndUnreadOnly(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", bytes.NewReader([]byte("ok")))
	c.Request.ContentLength = 12 << 20
	require.True(t, g.canQueueUnread(c, g.regular, 12))
	require.False(t, g.canQueueUnread(c, g.regular, 17))
	require.False(t, g.canQueueUnread(c, g.small, 1))
	c.Request.ContentLength = -1
	require.False(t, g.canQueueUnread(c, g.regular, 8))
	c.Request.ContentLength = 12 << 20
	c.Request.Header.Set("Content-Encoding", "gzip")
	require.False(t, g.canQueueUnread(c, g.regular, 12))
	c.Request.Header.Del("Content-Encoding")
	c.Set(leaseKey, &readLease{})
	require.False(t, g.canQueueUnread(c, g.regular, 12))
	for i := 0; i < 32; i++ {
		if i >= 16 {
			require.False(t, g.regular.register(90, false))
		}
		require.True(t, g.regular.register(int64(i%4), true))
		if i == 28 {
			require.False(t, g.regular.register(0, true), "per-owner cap remains in force")
		}
	}
	require.False(t, g.regular.register(90, true))
	for i := 0; i < 32; i++ {
		g.regular.unregister(int64(i % 4))
	}
	reclaimed(t, g)
}

func TestResponsesAdmissionDistinguishesQueueFullAndTimeout(t *testing.T) {
	g := NewReadGate(128, 8, 16, 1, 250*time.Millisecond)
	require.True(t, g.regular.slots.TryAcquire(128))
	rt := gateEngine(g, func(c *gin.Context) { t.Error("overloaded request forwarded") })
	r1, reads1 := probeRequest(t.Context(), 12<<20)
	q := runInBackground(rt, r1)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	r2, reads2 := probeRequest(t.Context(), 12<<20)
	full := waitResponse(t, runInBackground(rt, r2))
	timeout := waitResponse(t, q)
	require.Equal(t, 503, full.Code)
	require.Equal(t, 503, timeout.Code)
	require.Zero(t, reads1.n.Load())
	require.Zero(t, reads2.n.Load())
	require.Equal(t, full.Body.String(), timeout.Body.String())
	require.Equal(t, full.Result().Header, timeout.Result().Header)
	stats := g.ResponsesBudgetStats()
	require.EqualValues(t, 2, stats.Rejected)
	require.EqualValues(t, 1, stats.QueueFull)
	require.EqualValues(t, 1, stats.TimedOut)
	g.regular.slots.Release(128)
	reclaimed(t, g)
}

func TestResponsesAdmissionKeepsQueuePositionBetweenChecks(t *testing.T) {
	for _, phase := range []string{"memory-first", "capacity-first", "cancel-after-capacity"} {
		t.Run(phase, func(t *testing.T) {
			g := NewReadGate(128, 8, 1, 1, 4*time.Second)
			l := g.regular
			// The only normal place is occupied by our 32 MiB caller.
			// A later short upload can use an extra unread-only place.
			require.True(t, l.slots.TryAcquire(128))
			var free atomic.Uint64
			if phase != "memory-first" {
				free.Store(1088 << 20)
			}
			var sawPressure atomic.Bool
			g.available = func() uint64 {
				n := free.Load()
				if n == 0 {
					sawPressure.Store(true)
				}
				return n
			}
			var pendingInHandler atomic.Int64
			rt := gateEngine(g, func(c *gin.Context) {
				pendingInHandler.Store(int64(waitCount(l)))
				c.Status(http.StatusNoContent)
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, read := probeRequest(ctx, 32<<20)
			result := runInBackground(rt, req)
			blockedOnSlots := func() bool {
				l.slots.mu.Lock()
				defer l.slots.mu.Unlock()
				return l.slots.waiters.Len() == 1
			}
			require.Eventually(t, func() bool {
				return waitCount(l) == 1 && (phase == "memory-first" || blockedOnSlots())
			}, time.Second, time.Millisecond)
			require.True(t, l.register(22, true))
			if phase == "memory-first" {
				free.Store(1088 << 20)
				require.Eventually(t, blockedOnSlots, time.Second, time.Millisecond)
			} else {
				free.Store(0)
			}
			require.Equal(t, 2, waitCount(l))
			require.Zero(t, read.n.Load())
			l.slots.Release(128)
			if phase != "memory-first" {
				require.Eventually(t, func() bool {
					_, used := l.slots.snapshot()
					return sawPressure.Load() && waitCount(l) == 2 && used == 32 && !blockedOnSlots()
				}, time.Second, time.Millisecond)
				require.Zero(t, read.n.Load())
			}
			if phase == "cancel-after-capacity" {
				cancel()
				require.Equal(t, 499, waitResponse(t, result).Code)
				require.Zero(t, read.n.Load())
			} else {
				free.Store(1088 << 20)
				require.Equal(t, http.StatusNoContent, waitResponse(t, result).Code)
				require.EqualValues(t, 1, pendingInHandler.Load())
			}
			require.Equal(t, 1, waitCount(l))
			l.unregister(22)
			require.Zero(t, g.ResponsesBudgetStats().Rejected)
			reclaimed(t, g)
		})
	}
}
