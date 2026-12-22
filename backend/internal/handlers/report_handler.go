package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"courselms/backend/internal/database"
	"courselms/backend/internal/reports"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type ReportHandler struct {
	storage *database.Storage
	service *reports.WeeklyReportService
}

func NewReportHandler(storage *database.Storage, service *reports.WeeklyReportService) *ReportHandler {
	return &ReportHandler{
		storage: storage,
		service: service,
	}
}

// GetParentWeeklyReports returns weekly reports delivered to the Parent Dashboard
// for a verified child (age <= 18) mapped exclusively to the logged-in parent.
// GET /api/v1/parent/weekly-reports?student_uid=...
func (h *ReportHandler) GetParentWeeklyReports(c *gin.Context) {
	roleVal, _ := c.Get("userRole")
	role, _ := roleVal.(string)
	if strings.ToLower(strings.TrimSpace(role)) != "parent" {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"message": "Parent account access required",
		})
		return
	}

	uidVal, _ := c.Get("uid")
	parentUID, _ := uidVal.(string)
	studentUID := strings.TrimSpace(c.Query("student_uid"))
	if parentUID == "" || studentUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "student_uid is required",
		})
		return
	}

	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Database unavailable",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// Verify exclusive parent-child link
	var link ParentChildLink
	err := h.storage.Mongo.Collection("parent_child_links").FindOne(ctx, bson.M{
		"parent_uid":  parentUID,
		"student_uid": studentUID,
		"status":      "verified",
	}).Decode(&link)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"message": "You do not have access to this student's reports",
		})
		return
	}

	cursor, err := h.storage.Mongo.Collection("weekly_reports").Find(
		ctx,
		bson.M{
			"parent_uid":  parentUID,
			"student_uid": studentUID,
			"target":      "parent_dashboard",
		},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(12),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to fetch weekly reports",
		})
		return
	}
	defer cursor.Close(ctx)

	list := make([]reports.WeeklyReportDoc, 0)
	_ = cursor.All(ctx, &list)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"reports": list,
	})
}

// GetMyWeeklyReports returns weekly reports generated for the authenticated learner.
// GET /api/v1/reports/weekly
func (h *ReportHandler) GetMyWeeklyReports(c *gin.Context) {
	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	if uid == "" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Unauthorized",
		})
		return
	}

	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Database unavailable",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	cursor, err := h.storage.Mongo.Collection("weekly_reports").Find(
		ctx,
		bson.M{"student_uid": uid},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(12),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to fetch weekly reports",
		})
		return
	}
	defer cursor.Close(ctx)

	list := make([]reports.WeeklyReportDoc, 0)
	_ = cursor.All(ctx, &list)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"reports": list,
	})
}

// TriggerWeeklyReports runs the weekly report generation & age-based dispatch immediately.
// POST /api/v1/reports/weekly/trigger
func (h *ReportHandler) TriggerWeeklyReports(c *gin.Context) {
	if h.service == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Weekly report service unavailable",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()

	summary, err := h.service.GenerateAndDispatchAll(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to generate weekly reports",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"summary": summary,
	})
}
