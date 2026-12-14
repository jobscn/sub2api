package handler

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestPromptCacheUserEndpoints(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	saved := cachediag.Default
	store := cachediag.New("")
	cachediag.Default = func() *cachediag.Store { return store }
	defer func() { cachediag.Default = saved }()
	h := &UsageHandler{}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		id, _ := strconv.ParseInt(c.GetHeader("X-Test-Owner"), 10, 64)
		if id > 0 {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: id})
		}
	})
	router.GET("/usage/cache-diagnostics", h.PromptCache)
	router.POST("/usage/cache-diagnostics", h.PromptCache)
	router.GET("/usage/cache-diagnostics/:event/:side", h.PromptCache)
	call := func(id, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/usage/cache-diagnostics"+path, bytes.NewBufferString(`{"enabled":true}`))
		req.Header.Set("X-Test-Owner", id)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	if call("", "POST", "").Code != 401 || call("77", "POST", "").Code != 200 {
		t.Fatal("auth")
	}
	defer store.Set(77, false, time.Now())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/responses", nil)
	c.Request.Header.Set("session_id", "test-conv")
	key := &service.APIKey{ID: 20, UserID: 77}
	acc := &service.Account{ID: 3}
	b := []byte(`{"input":[{"role":"user","content":"hello"}]}`)
	r := &service.OpenAIForwardResult{Model: "test", Usage: service.OpenAIUsage{InputTokens: 20000, CacheReadInputTokens: 18000}}
	observePromptCache(c, key, acc, r, b, "ws_first", "route", time.Now())
	r.Usage.CacheReadInputTokens = 0
	observePromptCache(c, key, acc, r, b, "ws_before_request", "route", time.Now())
	var result struct {
		Data cachediag.State `json:"data"`
	}
	w := call("77", "GET", "")
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Data.Pair == "" {
		t.Fatal(w.Body.String())
	}
	path := "/" + result.Data.Pair + "/before"
	if call("78", "GET", path).Code != 404 || call("", "GET", path).Code != 401 {
		t.Fatal("cross-user")
	}
	snap := call("77", "GET", path)
	if snap.Code != 200 || !bytes.Equal(snap.Body.Bytes(), b) || snap.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal(snap)
	}
	if !bytes.Equal(call("77", "GET", path+"?preview=4").Body.Bytes(), b[4:]) {
		t.Fatal("preview")
	}
}
