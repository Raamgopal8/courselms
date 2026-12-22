package handlers

import (
	"net/http"

	"courselms/backend/internal/audit"
	"courselms/backend/internal/models"

	"github.com/gin-gonic/gin"
)

type AuditHandler struct {
	auditService *audit.AuditService
}

func NewAuditHandler(auditService *audit.AuditService) *AuditHandler {
	return &AuditHandler{
		auditService: auditService,
	}
}

// GetAuditLogs provides filterable query access to historical audit logs
func (h *AuditHandler) GetAuditLogs(c *gin.Context) {
	var filter models.AuditFilter
	if err := c.ShouldBindQuery(&filter); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid query parameters for audit log filter",
		})
		return
	}

	logs, total, err := h.auditService.QueryLogs(c.Request.Context(), filter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to retrieve audit events",
			"error":   err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"logs":    logs,
		"total":   total,
		"limit":   filter.Limit,
		"offset":  filter.Offset,
	})
}

// GetAuditStats returns summarized counts for SIEM dashboards
func (h *AuditHandler) GetAuditStats(c *gin.Context) {
	stats, err := h.auditService.GetStats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to calculate audit statistics",
			"error":   err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"stats":   stats,
	})
}
