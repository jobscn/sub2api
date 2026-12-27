package middleware

import (
	"net/http"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// RequestBodyLimit 使用 MaxBytesReader 限制请求体大小。
func RequestBodyLimit(maxBytes int64, budgets ...*pkghttputil.BodyMemoryBudget) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isResponsesPost(c) {
			service.BeginGatewayClock(c)
		}
		if len(budgets) > 0 {
			ctx, release := pkghttputil.WithRequestBodyMemoryBudget(c.Request.Context(), budgets[0])
			defer release()
			c.Request = c.Request.WithContext(ctx)
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		// A pooled gin.Context otherwise retains the preread body until
		// reuse. Keep any independently retained request pointer intact.
		defer func() {
			if c.Request != nil {
				if _, ok := c.Request.Body.(*pkghttputil.PrereadBody); ok {
					req := c.Request.WithContext(c.Request.Context())
					req.Body, req.GetBody = http.NoBody, nil
					c.Request = req
				}
			}
		}()
		c.Next()
	}
}
