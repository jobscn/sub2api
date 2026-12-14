package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/cachediag"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

func beginPromptCache(c *gin.Context, k *service.APIKey) cachediag.Ticket {
	if k == nil {
		return cachediag.Ticket{}
	}
	s := service.ExtractClientSessionID(c)
	conv := strings.TrimSpace(c.GetHeader("conversation_id"))
	if s == "" || len(conv) > 255 || strings.ContainsAny(conv, "\x00\r\n") {
		return cachediag.Ticket{}
	}
	return cachediag.SiteWide().Begin(k.UserID, k.ID, s+"\x00"+conv, time.Now())
}
func observePromptCache(c *gin.Context, t cachediag.Ticket, k *service.APIKey, account *service.Account, r *service.OpenAIForwardResult, body []byte, source string) {
	if !t.Valid() || k == nil || account == nil || r == nil || !r.SucceededForScheduling() || service.GetOpsCyberPolicy(c) != nil {
		return
	}
	model := r.Model
	if model == "" {
		model = r.UpstreamModel
	}
	var group int64
	if k.GroupID != nil {
		group = *k.GroupID
	}
	cachediag.SiteWide().Complete(t, cachediag.Result{
		Observation: cachediag.Observation{ID: r.RequestID, At: time.Now(), Input: r.Usage.InputTokens, Cached: r.Usage.CacheReadInputTokens},
		Account:     account.ID, Group: group, Model: model, Source: source, Known: r.Usage.HasReportedCacheRead(), Owned: strings.HasPrefix(source, "ws_"),
	}, body)
}
func (h *UsageHandler) AdminCacheMisses(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	sub, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || sub.UserID <= 0 {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	role, _ := middleware.GetUserRoleFromContext(c)
	if role != service.RoleAdmin || c.GetString("auth_method") != service.AuditAuthMethodJWT {
		response.Forbidden(c, "Administrator session required")
		return
	}
	s := cachediag.SiteWide()
	now := time.Now()
	if rawID := c.Param("event"); rawID != "" {
		id, err := strconv.ParseUint(rawID, 10, 64)
		if err != nil {
			response.NotFound(c, "Original request unavailable")
			return
		}
		side := c.DefaultQuery("side", "after")
		if side != "before" && side != "after" {
			response.BadRequest(c, "Invalid request side")
			return
		}
		found, err := s.DownloadSide(id, side == "before", now, func(size int) io.Writer {
			c.Header("Content-Length", strconv.Itoa(size))
			c.Header("Content-Type", "application/octet-stream")
			c.Header("Content-Disposition", "attachment; filename=cache-miss-"+strconv.FormatUint(id, 10)+"-"+side+".json")
			return c.Writer
		})
		if !found || (err != nil && !c.Writer.Written()) {
			c.Writer.Header().Del("Content-Length")
			c.Writer.Header().Del("Content-Disposition")
			response.NotFound(c, "Original request unavailable")
		} else if err != nil {
			c.Abort()
		}
		return
	}
	page, size := response.ParsePagination(c)
	start, se := time.Parse(time.RFC3339Nano, c.Query("start_time"))
	end, ee := time.Parse(time.RFC3339Nano, c.Query("end_time"))
	num := func(q string) int64 { n, _ := strconv.ParseInt(c.Query(q), 10, 64); return n }
	user, key, account, group, model := num("user_id"), num("api_key_id"), num("account_id"), num("group_id"), c.Query("model")
	type Row struct {
		cachediag.Incident
		EventID string `json:"event_id"`
	}
	rows := make([]Row, 0)
	for _, e := range s.List(now) {
		if user > 0 && e.User != user || key > 0 && e.Key != key || account > 0 && e.Account != account || group > 0 && e.Group != group || model != "" && e.Model != model || se == nil && e.After.At.Before(start) || ee == nil && e.After.At.After(end) {
			continue
		}
		rows = append(rows, Row{e, strconv.FormatUint(e.ID, 10)})
	}
	if c.Query("sort_by") == "model" {
		slices.SortStableFunc(rows, func(a, b Row) int { return strings.Compare(b.Model, a.Model) })
	}
	if c.Query("sort_order") == "asc" {
		slices.Reverse(rows)
	}
	total := len(rows)
	if page > (total+size-1)/size {
		rows = rows[:0]
	} else {
		start := (page - 1) * size
		rows = rows[start:min(start+size, total)]
	}
	response.Paginated(c, rows, int64(total), page, size)
}
