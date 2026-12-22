package handlers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type AssessmentHandler struct {
	storage *database.Storage
}

func NewAssessmentHandler(storage *database.Storage) *AssessmentHandler {
	return &AssessmentHandler{storage: storage}
}

type assessmentAttemptDoc struct {
	UID               string     `bson:"uid"`
	AssessmentID      string     `bson:"assessment_id"`
	AttemptsRemaining int        `bson:"attempts_remaining"`
	AttemptsUsed      int        `bson:"attempts_used"`
	CooldownUntil     *time.Time `bson:"cooldown_until,omitempty"`
	UpdatedAt         time.Time  `bson:"updated_at"`
}

const (
	initialMaxAttempts = 3
	cooldownDuration   = 3 * time.Hour
)

func (h *AssessmentHandler) resolveUID(c *gin.Context, fallbackUID string) string {
	if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
		if s, ok := ctxUID.(string); ok && s != "" {
			return s
		}
	}
	if fallbackUID != "" {
		return fallbackUID
	}
	return "default-recorded-user"
}

func (h *AssessmentHandler) loadAndEvaluateCycle(ctx context.Context, uid, assessmentID string) (*assessmentAttemptDoc, error) {
	now := time.Now().UTC()

	if h.storage.CourseProgress == nil {
		return &assessmentAttemptDoc{
			UID:               uid,
			AssessmentID:      assessmentID,
			AttemptsRemaining: initialMaxAttempts,
			AttemptsUsed:      0,
			UpdatedAt:         now,
		}, nil
	}

	coll := h.storage.CourseProgress.Collection("assessment_attempts")
	var doc assessmentAttemptDoc
	err := coll.FindOne(ctx, bson.M{"uid": uid, "assessment_id": assessmentID}).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		doc = assessmentAttemptDoc{
			UID:               uid,
			AssessmentID:      assessmentID,
			AttemptsRemaining: initialMaxAttempts,
			AttemptsUsed:      0,
			CooldownUntil:     nil,
			UpdatedAt:         now,
		}
		_, _ = coll.InsertOne(ctx, doc)
		return &doc, nil
	}
	if err != nil {
		return nil, err
	}

	// Server-side cycle check: if 3-hour cooldown has elapsed, grant +1 attempt
	if doc.CooldownUntil != nil && !now.Before(*doc.CooldownUntil) {
		doc.AttemptsRemaining = 1
		doc.CooldownUntil = nil
		doc.UpdatedAt = now
		_, _ = coll.UpdateOne(
			ctx,
			bson.M{"uid": uid, "assessment_id": assessmentID},
			bson.M{
				"$set": bson.M{
					"attempts_remaining": doc.AttemptsRemaining,
					"cooldown_until":     nil,
					"updated_at":         now,
				},
			},
		)
	}

	return &doc, nil
}

func formatRemainingHMS(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

// GetAttemptStatus returns the server-synchronized attempt availability & real-time cooldown clock
func (h *AssessmentHandler) GetAttemptStatus(c *gin.Context) {
	assessmentID := c.DefaultQuery("assessmentId", "module-3")
	uid := h.resolveUID(c, c.Query("uid"))

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	doc, err := h.loadAndEvaluateCycle(ctx, uid, assessmentID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Unable to check status"})
		return
	}

	now := time.Now().UTC()
	var remainingSec int64
	cooldownActive := false
	var cooldownUntilUnix int64

	if doc.AttemptsRemaining <= 0 && doc.CooldownUntil != nil && doc.CooldownUntil.After(now) {
		cooldownActive = true
		remainingSec = int64(doc.CooldownUntil.Sub(now).Seconds())
		if remainingSec < 1 {
			remainingSec = 1
		}
		cooldownUntilUnix = doc.CooldownUntil.Unix()
	}

	msg := ""
	if cooldownActive {
		msg = fmt.Sprintf("%s left before next attempt", formatRemainingHMS(remainingSec))
	}

	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"canAttempt":           !cooldownActive && doc.AttemptsRemaining > 0,
		"cooldownActive":       cooldownActive,
		"cooldownRemainingSec": remainingSec,
		"cooldownUntilUnix":    cooldownUntilUnix,
		"serverTimeUnix":       now.Unix(),
		"message":              msg,
	})
}

type startAttemptRequest struct {
	UID          string `json:"uid,omitempty"`
	AssessmentID string `json:"assessmentId"`
}

// StartAttempt consumes 1 attempt and starts the 3-hour server-side cooldown once attempts reach 0
func (h *AssessmentHandler) StartAttempt(c *gin.Context) {
	var req startAttemptRequest
	_ = c.ShouldBindJSON(&req)
	if req.AssessmentID == "" {
		req.AssessmentID = "module-3"
	}
	uid := h.resolveUID(c, req.UID)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	doc, err := h.loadAndEvaluateCycle(ctx, uid, req.AssessmentID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Unable to start"})
		return
	}

	now := time.Now().UTC()

	// Reject if currently in 3-hour server cooldown
	if doc.AttemptsRemaining <= 0 && doc.CooldownUntil != nil && doc.CooldownUntil.After(now) {
		remainingSec := int64(doc.CooldownUntil.Sub(now).Seconds())
		if remainingSec < 1 {
			remainingSec = 1
		}
		c.JSON(http.StatusTooManyRequests, gin.H{
			"success":              false,
			"canAttempt":           false,
			"cooldownActive":       true,
			"cooldownRemainingSec": remainingSec,
			"cooldownUntilUnix":    doc.CooldownUntil.Unix(),
			"serverTimeUnix":       now.Unix(),
			"message":              fmt.Sprintf("%s left before next attempt", formatRemainingHMS(remainingSec)),
		})
		return
	}

	// Consume 1 attempt
	doc.AttemptsRemaining--
	if doc.AttemptsRemaining < 0 {
		doc.AttemptsRemaining = 0
	}
	doc.AttemptsUsed++
	doc.UpdatedAt = now

	// If all available attempts are now used, start the 3-hour cooldown for the next +1 attempt
	if doc.AttemptsRemaining == 0 {
		until := now.Add(cooldownDuration)
		doc.CooldownUntil = &until
	} else {
		doc.CooldownUntil = nil
	}

	if h.storage.CourseProgress != nil {
		coll := h.storage.CourseProgress.Collection("assessment_attempts")
		_, _ = coll.UpdateOne(
			ctx,
			bson.M{"uid": uid, "assessment_id": req.AssessmentID},
			bson.M{
				"$set": bson.M{
					"attempts_remaining": doc.AttemptsRemaining,
					"attempts_used":      doc.AttemptsUsed,
					"cooldown_until":     doc.CooldownUntil,
					"updated_at":         now,
				},
			},
			options.Update().SetUpsert(true),
		)
	}

	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"canAttempt":           true,
		"cooldownActive":       false,
		"cooldownRemainingSec": 0,
		"serverTimeUnix":       now.Unix(),
	})
}
