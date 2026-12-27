package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// GetResponsesBudget exposes local counters only to the admin settings API.
func (h *SettingHandler) GetResponsesBudget(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	state, err := h.settingService.GetResponsesBudget(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, state)
}

func (h *SettingHandler) UpdateResponsesBudget(c *gin.Context) {
	var req struct {
		Budget *int64 `json:"budget_mib" binding:"required"`
		Buffer *int64 `json:"buffer_mib" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Budget == nil || req.Buffer == nil {
		response.BadRequest(c, "budget_mib and buffer_mib must both be specified as integers")
		return
	}
	opts := service.ResponsesBudgetOptions{BudgetMiB: *req.Budget, BufferMiB: *req.Buffer}
	if err := opts.Validate(); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	state, err := h.settingService.UpdateResponsesBudget(c.Request.Context(), opts)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, state)
}
