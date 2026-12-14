package handler

import (
	"encoding/json"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdminCacheMisses(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	r := gin.New()
	h := &UsageHandler{}
	r.Use(func(c *gin.Context) {
		actor := c.GetHeader("X-Test-Actor")
		if actor == "" {
			return
		}
		role, method := service.RoleAdmin, service.AuditAuthMethodJWT
		if actor == "user" {
			role = "user"
		}
		if actor == "key" {
			method = "admin_api_key"
		}
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 42})
		c.Set(string(middleware.ContextKeyUserRole), role)
		c.Set("auth_method", method)
	})
	path := "/admin/usage/cache-misses"
	r.GET(path, h.AdminCacheMisses)
	r.GET(path+"/:event/request", h.AdminCacheMisses)
	call := func(actor, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		q := httptest.NewRequest("GET", path, nil)
		q.Header.Set("X-Test-Actor", actor)
		r.ServeHTTP(w, q)
		return w
	}
	for actor, want := range map[string]int{"": 401, "user": 403, "key": 403} {
		for _, p := range []string{path, path + "/123/request"} {
			if w := call(actor, p); w.Code != want {
				t.Fatal(actor, p, w.Code)
			}
		}
	}
	s := cachediag.SiteWide()
	now := time.Now().Add(-time.Second)
	const prior = `{"input":"before"}`
	const body = `{"input":"synthetic"}`
	for i, n := range []int{18000, 0} {
		at := now.Add(time.Duration(i) * time.Millisecond)
		request := body
		if i == 0 {
			request = prior
		}
		ticket := s.Begin(88, 12, "foreign owner", at)
		s.Complete(ticket, cachediag.Result{Known: true, Observation: cachediag.Observation{ID: fmt.Sprint(i + 1), At: at, Input: 20000, Cached: n}}, []byte(request))
	}
	var data struct {
		Data struct {
			Items []struct {
				ID    string `json:"event_id"`
				Owner int64  `json:"user_id"`
			} `json:"items"`
		} `json:"data"`
	}
	w := call("admin", path+"?user_id=88")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Data.Items) != 1 || data.Data.Items[0].Owner != 88 {
		t.Fatal(w.Body.String())
	}
	download := path + "/" + data.Data.Items[0].ID + "/request"
	for until := time.Now().Add(6 * time.Second); ; {
		w = call("admin", download)
		if w.Code == 200 {
			break
		}
		if time.Now().After(until) {
			t.Fatal(w.Body.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if b := call("admin", download+"?side=before"); b.Code != 200 || b.Body.String() != prior || call("key", download+"?side=before").Code != 403 {
		t.Fatal("wrong before response", b.Code, b.Body.String())
	}
	if b := call("admin", download+"?side=wrong"); b.Code != 400 {
		t.Fatal(b.Code)
	}
	if w.Body.String() != body || w.Header().Get("Cache-Control") != "private, no-store" || call("user", download).Code != 403 {
		t.Fatal(w.Body.String())
	}
}
