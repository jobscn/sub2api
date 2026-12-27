//go:build unit

package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

type observedRead struct {
	r io.Reader
	n atomic.Int64
}

func (b *observedRead) Read(p []byte) (int, error) {
	n, e := b.r.Read(p)
	b.n.Add(int64(n))
	return n, e
}

func (b *observedRead) Close() error { return nil }

func probeRequest(ctx context.Context, size int64) (*http.Request, *observedRead) {
	r := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
	b := &observedRead{r: strings.NewReader(`{"model":"example"}`)}
	r.Body = b
	r.ContentLength = size
	r.Header.Set("Content-Type", "application/json")
	return r, b
}

func gateEngine(g *ReadGate, terminal gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/responses", RequestBodyLimit(256<<20, hu.NewBodyMemoryBudget(224<<20)), func(c *gin.Context) {
		c.Set(string(ContextKeyUser), AuthSubject{UserID: 11, Concurrency: 32})
		c.Next()
	}, g.Before, GroupModelAllowlist(), RejectConflictingRequestFields(), g.Settle, terminal)
	return r
}

func waitCount(l *pendingLane) int { l.mu.Lock(); defer l.mu.Unlock(); return l.pending }

func runInBackground(r *gin.Engine, q *http.Request) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { w := httptest.NewRecorder(); r.ServeHTTP(w, q); ch <- w }()
	return ch
}

func waitResponse(t *testing.T, ch <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("request never returned")
		return nil
	}
}

func reclaimed(t *testing.T, g *ReadGate) {
	t.Helper()
	require.Zero(t, g.preparing.Load())
	for _, l := range []*pendingLane{g.regular, g.small, g.probes} {
		require.Zero(t, waitCount(l))
		require.Empty(t, l.owners)
		limit, used := l.slots.snapshot()
		require.Zero(t, used)
		require.True(t, l.slots.TryAcquire(limit))
		l.slots.Release(limit)
	}
}

func TestResponsesAdmissionNoBodyWhileQueuedAndSmallLane(t *testing.T) {
	g := NewReadGate(104, 8, 2, 1, time.Second)
	require.True(t, g.regular.slots.TryAcquire(90))
	rt := gateEngine(g, func(c *gin.Context) { c.String(200, "ok") })
	wait, read := probeRequest(context.Background(), 35<<20)
	result := runInBackground(rt, wait)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	require.Zero(t, read.n.Load())
	req, rd := probeRequest(context.Background(), 35<<20)
	full := waitResponse(t, runInBackground(rt, req))
	require.Equal(t, 503, full.Code)
	require.Equal(t, "1", full.Header().Get("Retry-After"))
	require.Zero(t, rd.n.Load())
	small, _ := probeRequest(context.Background(), 1000)
	out := waitResponse(t, runInBackground(rt, small))
	require.Equal(t, 200, out.Code)
	require.Empty(t, out.Header().Get("Server-Timing"))
	require.Zero(t, read.n.Load())
	g.regular.slots.Release(90)
	out = waitResponse(t, result)
	require.Equal(t, 200, out.Code)
	require.Positive(t, read.n.Load())
	require.Empty(t, out.Result().Header.Get("Server-Timing"))
	require.Equal(t, "ok", out.Body.String())
	reclaimed(t, g)
}

func TestResponsesAdmissionTimeoutCancelDeadline(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		g := NewReadGate(104, 8, 2, 1, 80*time.Millisecond)
		require.True(t, g.regular.slots.TryAcquire(104))
		rt := gateEngine(g, func(c *gin.Context) { t.Error("reached handler") })
		ctx, stop := context.WithCancel(context.Background())
		req, b := probeRequest(ctx, 4<<20)
		ch := runInBackground(rt, req)
		require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
		if cancel {
			stop()
		}
		out := waitResponse(t, ch)
		stop()
		if cancel {
			require.Equal(t, 499, out.Code)
			require.Empty(t, out.Body.String())
		} else {
			require.Equal(t, 503, out.Code)
			require.Empty(t, out.Result().Header.Get("Server-Timing"))
			require.NotEmpty(t, out.Header().Get("Retry-After"))
		}
		require.Zero(t, b.n.Load())
		g.regular.slots.Release(104)
		reclaimed(t, g)
	}
}

func TestResponsesAdmissionPressureRecheck(t *testing.T) {
	g := NewReadGate(104, 8, 2, 1, 250*time.Millisecond)
	var busy atomic.Bool
	g.available = func() uint64 {
		if busy.Load() {
			return 110 << 20
		}
		return 1024 << 20
	}
	require.True(t, g.regular.slots.TryAcquire(104))
	rt := gateEngine(g, func(c *gin.Context) { t.Error("handler called") })
	req, rd := probeRequest(context.Background(), 34<<20)
	ch := runInBackground(rt, req)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	busy.Store(true)
	g.regular.slots.Release(104)
	require.Equal(t, 503, waitResponse(t, ch).Code)
	require.Zero(t, rd.n.Load())
	reclaimed(t, g)
}

func TestResponsesAdmissionCompressedAndChunked(t *testing.T) {
	for _, enc := range []string{"gzip", "zstd", "chunked"} {
		t.Run(enc, func(t *testing.T) {
			// The invariant is that all three decoding paths can reach the
			// handler before any one returns. Allow for slow race-instrumented
			// decompression. Timeout behavior has its own test.
			g := NewReadGate(104, 8, 8, 8, 10*time.Second)
			var arrived atomic.Int64
			ready := make(chan struct{}, 3)
			release := make(chan struct{})
			rt := gateEngine(g, func(c *gin.Context) {
				if c.Request.ContentLength != 5<<20 {
					t.Errorf("bad normalized length %d", c.Request.ContentLength)
				}
				arrived.Add(1)
				ready <- struct{}{}
				<-release
				c.String(200, "ok")
			})
			pre := `{"input":"`
			suf := `"}`
			src := []byte(pre + strings.Repeat("S", (5<<20)-len(pre)-len(suf)) + suf)
			var b bytes.Buffer
			switch enc {
			case "gzip":
				w := gzip.NewWriter(&b)
				_, err := w.Write(src)
				require.NoError(t, err)
				require.NoError(t, w.Close())
			case "zstd":
				w, err := zstd.NewWriter(&b, zstd.WithEncoderConcurrency(1))
				require.NoError(t, err)
				_, err = w.Write(src)
				require.NoError(t, err)
				require.NoError(t, w.Close())
			case "chunked":
				b.Write(src)
			}
			var results []<-chan *httptest.ResponseRecorder
			for range 3 {
				r := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(b.Bytes()))
				if enc == "chunked" {
					r.ContentLength = -1
					r.TransferEncoding = []string{enc}
				} else {
					r.Header.Set("Content-Encoding", enc)
				}
				r.Header.Set("Content-Type", "application/json")
				results = append(results, runInBackground(rt, r))
			}
			timer := time.NewTimer(10 * time.Second)
			defer timer.Stop()
			for range 3 {
				select {
				case <-ready:
				case <-timer.C:
					close(release)
					t.Fatalf("only %d/3 requests reached the handler together", arrived.Load())
				}
			}
			close(release)
			require.EqualValues(t, 3, arrived.Load())
			for _, res := range results {
				require.Equal(t, 200, waitResponse(t, res).Code)
			}
			reclaimed(t, g)
		})
	}
}

func TestResponsesAdmissionGuardAfterErrorsAndPanic(t *testing.T) {
	g := NewReadGate(104, 8, 2, 1, time.Second)
	rt := gateEngine(g, func(c *gin.Context) { panic("test") })
	req, _ := probeRequest(context.Background(), 2<<20)
	require.Panics(t, func() { rt.ServeHTTP(httptest.NewRecorder(), req) })
	reclaimed(t, g)
	r, _ := probeRequest(context.Background(), 2<<20)
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	require.Equal(t, 400, w.Code)
	reclaimed(t, g)
	r, _ = probeRequest(context.Background(), 2<<20)
	r.Body = io.NopCloser(strings.NewReader(`{"model":"a","model":"b"}`))
	w = httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	require.Equal(t, 400, w.Code)
	reclaimed(t, g)
}

func TestResponsesAdmissionCancellationRace(t *testing.T) {
	g := NewReadGate(104, 8, 16, 8, time.Second)
	rt := gateEngine(g, func(c *gin.Context) { c.String(200, "ok") })
	for cycle := 0; cycle < 40; cycle++ {
		require.True(t, g.regular.slots.TryAcquire(104))
		var wg sync.WaitGroup
		ctx, cancel := context.WithCancel(context.Background())
		for range 8 {
			r, _ := probeRequest(ctx, 2<<20)
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := httptest.NewRecorder()
				rt.ServeHTTP(w, r)
				if w.Code != 200 && w.Code != 499 {
					t.Error(fmt.Sprint("unexpected ", w.Code))
				}
			}()
		}
		wg.Add(1)
		go func() { defer wg.Done(); cancel() }()
		g.regular.slots.Release(104)
		wg.Wait()
		reclaimed(t, g)
	}
}

func TestResponsesAdmissionIncrementalUnknownLength(t *testing.T) {
	// Reuse an unmodified 9MiB payload. It must be accepted without artificial
	// truncation when credits exist and fail without parking if they do not.
	for _, busy := range []bool{false, true} {
		g := NewReadGate(128, 8, 16, 8, time.Second)
		if busy {
			require.True(t, g.regular.slots.TryAcquire(120))
		}
		rt := gateEngine(g, func(c *gin.Context) {
			data, e := hu.ReadRequestBodyWithPrealloc(c.Request)
			require.NoError(t, e)
			require.Len(t, data, 9<<20)
			c.Status(204)
		})
		r, _ := probeRequest(context.Background(), -1)
		r.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", 9<<20)))
		w := httptest.NewRecorder()
		rt.ServeHTTP(w, r)
		if busy {
			require.Equal(t, 503, w.Code)
			g.regular.slots.Release(120)
		} else {
			require.Equal(t, 204, w.Code)
		}
		reclaimed(t, g)
	}
}

func TestResponsesAdmissionPressureRecoversBeforeReading(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, 2*time.Second)
	var low atomic.Bool
	low.Store(true)
	seen := make(chan struct{}, 1)
	var samples atomic.Int32
	g.available = func() uint64 {
		if low.Load() {
			if samples.Add(1) >= 2 {
				select {
				case seen <- struct{}{}:
				default:
				}
			}
			return 168 << 20
		}
		return 1024 << 20
	}
	wait := make(chan time.Duration, 1)
	rt := gateEngine(g, func(c *gin.Context) {
		if c.Request.ContentLength > 0 && c.Request.URL.Query().Get("small") == "" {
			wait <- service.CurrentGatewayClock(c).Snapshot().Body
		}
		c.Status(http.StatusOK)
	})
	request, rd := probeRequest(context.Background(), 34<<20)
	done := runInBackground(rt, request)
	select {
	case <-seen:
	case <-time.After(time.Second):
		t.Fatal("no headroom check")
	}
	small, _ := probeRequest(context.Background(), 512)
	small.URL.RawQuery = "small=1"
	require.Equal(t, 200, waitResponse(t, runInBackground(rt, small)).Code)
	require.Zero(t, rd.n.Load())
	low.Store(false)
	require.Equal(t, 200, waitResponse(t, done).Code)
	select {
	case waited := <-wait:
		require.Positive(t, waited)
	case <-time.After(time.Second):
		t.Fatal("no duration")
	}
	reclaimed(t, g)
}

func TestResponsesAdmissionStagedReleaseOnce(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	lease := &readLease{lane: g.regular, cost: 36}
	require.True(t, g.regular.slots.TryAcquire(36))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(service.ResponsesBodyLeaseKey, lease)
	service.CompleteBodyPreparation(c)
	service.CompleteBodyPreparation(c)
	require.Equal(t, int64(30), lease.cost)
	require.True(t, g.regular.slots.TryAcquire(98))
	require.False(t, g.regular.slots.TryAcquire(1))
	g.regular.slots.Release(98)
	lease.release()
	lease.release()
	service.CompleteBodyPreparation(c)
	reclaimed(t, g)
}

func TestResponsesAdmissionAliasesAndWebSocket(t *testing.T) {
	cfg := config.GatewayConfig{ResponsesAdmissionMiB: 128, ResponsesAdmissionWaitSeconds: 1}
	before, after := ResponsesAdmission(&cfg)
	rt := gin.New()
	auth := func(c *gin.Context) {
		c.Set(string(ContextKeyUser), AuthSubject{UserID: 141, Concurrency: 8})
		c.Next()
	}
	terminal := func(c *gin.Context) {
		_, ok := c.Get(leaseKey)
		expected := c.Request.Method == "POST" && !strings.Contains(c.Request.URL.Path, "messages")
		require.Equal(t, expected, ok)
		require.Equal(t, expected, service.CurrentGatewayClock(c) != nil)
		c.Status(204)
	}
	for _, prefix := range []string{"", "/v1", "/backend-api/codex"} {
		for _, suffix := range []string{"/responses", "/responses/*subpath", "/messages"} {
			rt.POST(prefix+suffix, RequestBodyLimit(16<<20), auth, before, RejectConflictingRequestFields(), after, terminal)
		}
		rt.GET(prefix+"/responses", RequestBodyLimit(16<<20), auth, before, after, terminal)
	}
	for _, prefix := range []string{"", "/v1", "/backend-api/codex"} {
		for _, path := range []string{"/responses", "/responses/compact", "/messages"} {
			w := httptest.NewRecorder()
			rt.ServeHTTP(w, httptest.NewRequest("POST", prefix+path, strings.NewReader(`{"model":"example"}`)))
			require.Equal(t, 204, w.Code)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", prefix+"/responses", nil)
		r.Header.Set("Upgrade", "websocket")
		rt.ServeHTTP(w, r)
		require.Equal(t, 204, w.Code)
	}
}

func TestResponsesAdmissionNoQueuedLeaseAfterCancellation(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Minute)
	var first sync.Once
	entered := make(chan struct{})
	g.available = func() uint64 { first.Do(func() { close(entered) }); return 20 << 20 }
	rt := gateEngine(g, func(c *gin.Context) { t.Error("unexpected terminal call") })
	ctx, cancel := context.WithCancel(context.Background())
	req, rd := probeRequest(ctx, 35<<20)
	ch := runInBackground(rt, req)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("not waiting")
	}
	cancel()
	require.Equal(t, 499, waitResponse(t, ch).Code)
	require.Zero(t, rd.n.Load())
	reclaimed(t, g)
}

func TestResponsesAdmissionSmallBorrowDoesNotSerializeSubagents(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	require.True(t, g.small.slots.TryAcquire(8*smallUnitsPerMiB))
	rt := gateEngine(g, func(c *gin.Context) { c.Status(204) })
	req, body := probeRequest(context.Background(), 32<<10)
	w := waitResponse(t, runInBackground(rt, req))
	require.Equal(t, 204, w.Code)
	require.Positive(t, body.n.Load())
	g.small.slots.Release(8 * smallUnitsPerMiB)
	reclaimed(t, g)
}

func TestResponsesAdmissionFullLeaseCannotReleaseEarly(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	lease := readLease{lane: g.regular, cost: 128}
	require.True(t, g.regular.slots.TryAcquire(128))
	lease.FinishBodyPreparation()
	require.False(t, g.regular.slots.TryAcquire(1))
	lease.release()
	reclaimed(t, g)
}

func TestResponsesAdmissionPressureQueueBoundedByOwner(t *testing.T) {
	g := NewReadGate(128, 8, 2, 1, time.Second)
	g.available = func() uint64 { return 120 << 20 }
	rt := gateEngine(g, func(c *gin.Context) { t.Error("body should remain unread") })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, reader := probeRequest(ctx, 4<<20)
	ch := runInBackground(rt, r)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	next, nr := probeRequest(ctx, 4<<20)
	require.Equal(t, http.StatusServiceUnavailable, waitResponse(t, runInBackground(rt, next)).Code)
	require.Zero(t, nr.n.Load())
	cancel()
	require.Equal(t, 499, waitResponse(t, ch).Code)
	require.Zero(t, reader.n.Load())
	reclaimed(t, g)
}

func TestResponsesAdmissionPooledRequestDropsOnlyItsOwnReader(t *testing.T) {
	var detached *http.Request
	var pooled io.ReadCloser
	recorder := httptest.NewRecorder()
	rt := gin.New()
	rt.POST("/v1/responses", func(c *gin.Context) {
		c.Next()
		pooled = c.Request.Body
	}, RequestBodyLimit(16<<20), RejectConflictingRequestFields(), func(c *gin.Context) {
		detached = c.Request
		c.Status(204)
	})
	const data = `{"model":"original","input":"hello"}`
	rt.ServeHTTP(recorder, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(data)))
	require.Equal(t, 204, recorder.Code)
	require.Equal(t, http.NoBody, pooled)
	got, err := hu.ReadRequestBodyWithPrealloc(detached)
	require.NoError(t, err)
	require.Equal(t, data, string(got))
}
