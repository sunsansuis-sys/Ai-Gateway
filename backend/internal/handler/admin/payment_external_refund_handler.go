package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"strconv"
)

func (h *PaymentHandler) ListExternalRefunds(c *gin.Context) {
	page, size := response.ParsePagination(c)
	var orderID int64
	if value := c.Query("order_id"); value != "" {
		var err error
		orderID, err = strconv.ParseInt(value, 10, 64)
		if err != nil || orderID <= 0 {
			response.BadRequest(c, "Invalid order ID")
			return
		}
	}
	if size > 100 {
		size = 100
	}
	events, total, err := h.paymentService.ListExternalRefundEvents(c.Request.Context(), c.Query("status"), orderID, page, size)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Paginated(c, events, total, page, size)
}

func (h *PaymentHandler) GetExternalRefund(c *gin.Context) {
	id, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	event, err := h.paymentService.GetExternalRefundEvent(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	order, err := h.paymentService.GetOrderByID(c.Request.Context(), event.OrderID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	logs, err := h.paymentService.GetOrderAuditLogs(c.Request.Context(), event.OrderID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	attempts, rebates, err := h.paymentService.ExternalRefundEvidence(c.Request.Context(), event.OrderID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"event": event, "order": sanitizeAdminPaymentOrderForResponse(order), "audit_logs": logs, "attempts": attempts, "rebates": rebates})
}

func (h *PaymentHandler) ReviewExternalRefund(c *gin.Context) {
	id, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "An authenticated administrator is required")
		return
	}
	var req struct {
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request")
		return
	}
	event, err := h.paymentService.ReviewExternalRefund(c.Request.Context(), id, subject.UserID, req.Action, req.Note)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, event)
}
