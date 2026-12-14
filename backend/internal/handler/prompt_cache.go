package handler

import (
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func observePromptCache(c *gin.Context, key *service.APIKey, account *service.Account, result *service.OpenAIForwardResult, body []byte, stage, route string, started time.Time) {
	if key == nil || account == nil || result == nil || !result.SucceededForScheduling() || service.GetOpsCyberPolicy(c) != nil {
		return
	}
	session := service.ExtractClientSessionID(c)
	if session == "" {
		return
	}
	// If the client distinguishes thread from session, require both to match.
	conv := strings.TrimSpace(c.GetHeader("conversation_id"))
	if len(conv) > 255 || strings.ContainsAny(conv, "\x00\r\n") {
		return
	}
	if conv != "" {
		session += "\x00" + conv
	}
	model := result.UpstreamModel
	if model == "" {
		model = result.Model
	}
	cachediag.Default().Observe(cachediag.Sample{
		Scope:   cachediag.Scope{Owner: key.UserID, Key: key.ID, Session: session},
		Turn:    cachediag.Turn{At: time.Now(), Stage: stage, Input: result.Usage.InputTokens, Cached: result.Usage.CacheReadInputTokens},
		Account: account.ID, Model: model, Route: route, Started: started}, body)
}

// No caller-supplied user or API key selects the owner of a stored pair.
func (h *UsageHandler) PromptCache(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	sub, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || sub.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	s := cachediag.Default()
	now := time.Now()
	if c.Request.Method == "POST" {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if c.ShouldBindJSON(&req) != nil || req.Enabled == nil {
			response.BadRequest(c, "enabled is required")
			return
		}
		if !s.Set(sub.UserID, *req.Enabled, now) {
			response.Error(c, 429, "Capture capacity reached")
			return
		}
	}
	if id := c.Param("event"); id != "" {
		offset := -1
		if start, exists := c.GetQuery("preview"); exists {
			n, err := strconv.Atoi(start)
			if err != nil || n < 0 {
				response.BadRequest(c, "Invalid preview offset")
				return
			}
			offset = n
		}
		if !s.Read(sub.UserID, id, c.Param("side"), now, offset, func(size int) io.Writer {
			c.Header("Content-Length", strconv.Itoa(size))
			c.Header("Content-Type", "application/octet-stream")
			c.Header("Content-Disposition", "attachment; filename=observed-request.json")
			return c.Writer
		}) {
			if !c.Writer.Written() {
				c.Writer.Header().Del("Content-Length")
				c.Writer.Header().Del("Content-Disposition")
				response.NotFound(c, "Snapshot unavailable")
			} else {
				c.Abort()
			}
		}
		return
	}
	response.Success(c, s.List(sub.UserID, now))
}
