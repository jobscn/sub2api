//go:build unit

package middleware

import (
	"bytes"
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	hu "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func historyFixture() []byte {
	b := bytes.NewBufferString("{\"input\":[")
	item := []byte("{\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"hello\"}]},")
	b.Write(bytes.Repeat(item, 18000))
	b.WriteString("null]}")
	return b.Bytes()
}

func TestResponsesAdmissionStructureStringsAndEscapes(t *testing.T) {
	payload := historyFixture()
	saved := bytes.Clone(payload)
	require.Greater(t, preparationWeight(payload), readCost(int64(len(payload)))*2)
	require.True(t, bytes.Equal(payload, saved))
	text := append([]byte("{\"input\":\""), bytes.Repeat([]byte("quote\\\"[{,,,{\\\\\\\"tail"), 80000)...)
	text = append(text, '"', '}')
	require.Equal(t, readCost(int64(len(text))), preparationWeight(text))
	image := bytes.Repeat([]byte{'A'}, 2<<20)
	require.EqualValues(t, 2, preparationWeight(image))
	require.EqualValues(t, 1, preparationWeight([]byte("{}")))
}

func TestResponsesAdmissionStructureReservesAfterReadAndDrains(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Second)
	var room atomic.Uint64
	room.Store(150 << 20)
	g.available = room.Load
	payload := historyFixture()
	target := preparationWeight(payload)
	rt := gateEngine(g, func(c *gin.Context) {
		if g.preparing.Load() != target {
			t.Error("expected structural estimate")
		}
		b, e := hu.ReadRequestBodyWithPrealloc(c.Request)
		if e != nil || !bytes.Equal(b, payload) {
			t.Error("body changed")
		}
		if service.CurrentGatewayClock(c).Snapshot().Body <= 0 {
			t.Error("missing wait time")
		}
		c.Status(204)
	})
	q := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(payload))
	out := runInBackground(rt, q)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, 900*time.Millisecond, time.Millisecond)
	require.Zero(t, g.preparing.Load(), "no partial preparation credits while waiting")
	_, reserved := g.regular.slots.snapshot()
	require.Equal(t, readCost(int64(len(payload))), reserved)
	room.Store(1088 << 20)
	require.Equal(t, 204, waitResponse(t, out).Code)
	reclaimed(t, g)
}

func TestResponsesAdmissionDenseBodyCancelled(t *testing.T) {
	g := NewReadGate(128, 8, 16, 8, time.Minute)
	g.available = func() uint64 { return 150 << 20 }
	rt := gateEngine(g, func(c *gin.Context) { t.Error("unexpected handler") })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", bytes.NewReader(historyFixture()))
	out := runInBackground(rt, q)
	require.Eventually(t, func() bool { return waitCount(g.regular) == 1 }, time.Second, time.Millisecond)
	cancel()
	require.Equal(t, 499, waitResponse(t, out).Code)
	reclaimed(t, g)
}
