//go:build unit

package handler

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIGatewayStageTimes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, ping := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_early_headers", true: "SSE_heartbeat_committed"}[ping], func(t *testing.T) {
			var user, account atomic.Int32
			cache := &concurrencyCacheMock{
				acquireUserSlotFn:    func(context.Context, int64, int, string) (bool, error) { return user.Add(1) > 1, nil },
				acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return account.Add(1) > 1, nil },
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			clock := service.BeginGatewayClock(c)
			h := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 12*time.Millisecond)
			started := false
			release, e := h.AcquireUserSlotWithWait(c, 13, 8, ping, &started)
			require.NoError(t, e)
			require.NotNil(t, release)
			defer release()
			require.Equal(t, ping, started)
			releaseAcc, e := h.AcquireAccountSlotWithWaitTimeout(c, 23, 10, time.Second, ping, &started)
			require.NoError(t, e)
			require.NotNil(t, releaseAcc)
			defer releaseAcc()
			snap := clock.Snapshot()
			require.Zero(t, snap.First)
			require.Zero(t, snap.Body)
			require.GreaterOrEqual(t, snap.User, 90*time.Millisecond)
			require.GreaterOrEqual(t, snap.Account, 90*time.Millisecond)
			if ping {
				require.True(t, gatewayStreamHasOnlyHeartbeats(c))
				require.NotEmpty(t, w.Body.String())
				require.Empty(t, strings.ReplaceAll(w.Body.String(), string(SSEPingFormatComment), ""))
			}
			clock.MarkFirst()
			first := clock.Snapshot()
			require.GreaterOrEqual(t, first.First, first.Waiting())
			require.Equal(t, first.Waiting(), first.User+first.Account)
			// No extension of first output or queue attribution after semantic content.
			clock.MarkFirst()
			clock.Track(service.WaitAccount)()
			require.Equal(t, first, clock.Snapshot())
			vals := w.Result().Header.Values("Server-Timing")
			require.Empty(t, vals)
			t.Logf("heartbeat=%v queue_ms=%d user_ms=%d account_ms=%d first_ms=%d committed_headers=%d", ping, first.Waiting().Milliseconds(), first.User.Milliseconds(), first.Account.Milliseconds(), first.First.Milliseconds(), len(vals))
		})
	}
}

func TestOpenAIGatewayImmediateSlotsAndCancelledWait(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var allow atomic.Bool
	allow.Store(true)
	fn := func(context.Context, int64, int, string) (bool, error) { return allow.Load(), nil }
	h := NewConcurrencyHelper(service.NewConcurrencyService(&concurrencyCacheMock{acquireUserSlotFn: fn, acquireAccountSlotFn: fn}), SSEPingFormatComment, 20*time.Millisecond)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
	w := service.BeginGatewayClock(c)
	started := false
	r, e := h.AcquireUserSlotWithWait(c, 10, 8, false, &started)
	require.NoError(t, e)
	r()
	r, e = h.AcquireAccountSlotWithWaitTimeout(c, 14, 8, time.Second, false, &started)
	require.NoError(t, e)
	r()
	require.Zero(t, w.Snapshot().Waiting())
	require.Empty(t, c.Writer.Header().Values("Server-Timing"))
	allow.Store(false)
	time.AfterFunc(25*time.Millisecond, cancel)
	_, e = h.AcquireUserSlotWithWait(c, 10, 8, false, &started)
	require.ErrorIs(t, e, context.Canceled)
	require.Positive(t, w.Snapshot().User)
	require.Zero(t, w.Snapshot().First)
}
