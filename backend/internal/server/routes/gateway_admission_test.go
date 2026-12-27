//go:build unit

package routes

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	mw "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type admissionBody struct {
	io.Reader
	entered chan struct{}
	unblock <-chan struct{}
	once    sync.Once
	reads   atomic.Int32
}

func (b *admissionBody) Read(dst []byte) (int, error) {
	b.reads.Add(1)
	if b.entered != nil {
		b.once.Do(func() { close(b.entered) })
		<-b.unblock
	}
	return b.Reader.Read(dst)
}

func TestResponsesAdmissionSharesAllRegisteredHTTPAliases(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	cfg := &config.Config{Gateway: config.GatewayConfig{
		MaxBodySize: 4 << 20, TextMaxBodySize: 4 << 20, ResponsesAdmissionMiB: 2,
		ResponsesAdmissionWaitSeconds: 0, RequestBodyMemoryBudgetBytes: 16 << 20,
	}}
	RegisterGatewayRoutes(router, &handler.Handlers{Gateway: &handler.GatewayHandler{}, OpenAIGateway: &handler.OpenAIGatewayHandler{}, AsyncImage: handler.NewAsyncImageHandler(nil, nil)},
		mw.APIKeyAuthMiddleware(func(c *gin.Context) {
			id := int64(7)
			c.Set(string(mw.ContextKeyAPIKey), &service.APIKey{UserID: 11, GroupID: &id, Group: &service.Group{ID: id, Platform: service.PlatformOpenAI}})
			c.Set(string(mw.ContextKeyUser), mw.AuthSubject{UserID: 11, Concurrency: 16})
			c.Next()
		}), nil, nil, nil, nil, nil, cfg)
	// Matching the declared size is unnecessary here: reject the conflicting
	// fields before routing, without needing real model credentials.
	const payload = `{"model":"x","model":"y"}`
	post := func(route string, body io.Reader, size int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, route, body)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = size
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	first := &admissionBody{Reader: strings.NewReader(payload), entered: make(chan struct{}), unblock: release}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post("/v1/responses", first, 2<<20) }()
	select {
	case <-first.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no admitted reader")
	}
	for _, route := range []string{"/responses", "/responses/compact", "/v1/responses", "/v1/responses/compact", "/backend-api/codex/responses", "/backend-api/codex/responses/compact"} {
		body := &admissionBody{Reader: strings.NewReader(payload)}
		rec := post(route, body, 2<<20)
		require.Equal(t, 503, rec.Code, route)
		require.Zero(t, body.reads.Load(), route)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
	}
	// A small request and an unrelated route still reach normal validation.
	require.Equal(t, 400, post("/responses", strings.NewReader(payload), int64(len(payload))).Code)
	require.Equal(t, 400, post("/v1/messages", strings.NewReader(payload), 2<<20).Code)
	unblock()
	select {
	case rec := <-done:
		require.Equal(t, 400, rec.Code)
		next := post("/v1/responses", strings.NewReader(payload), 2<<20)
		require.Equal(t, rec.Code, next.Code)
		require.Equal(t, rec.Body.String(), next.Body.String())
	case <-time.After(3 * time.Second):
		t.Fatal("admission never released")
	}
}
