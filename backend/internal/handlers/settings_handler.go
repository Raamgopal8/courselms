package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"courselms/backend/internal/database"
	"courselms/backend/internal/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const userSettingsColl = "user_settings"

type SettingsHandler struct {
	storage *database.Storage
}

func NewSettingsHandler(storage *database.Storage) *SettingsHandler {
	h := &SettingsHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type UserSettingsDoc struct {
	UserUID          string    `json:"user_uid" bson:"user_uid"`
	DefaultSpeed     string    `json:"default_speed" bson:"default_speed"`
	SubtitleDefault  string    `json:"subtitle_default" bson:"subtitle_default"`
	AutoAdvance      bool      `json:"auto_advance" bson:"auto_advance"`
	VideoQuality     string    `json:"video_quality" bson:"video_quality"`
	WeeklyGoalHours  float64   `json:"weekly_goal_hours" bson:"weekly_goal_hours"`
	NewLessonAlert   bool      `json:"new_lesson_alert" bson:"new_lesson_alert"`
	DailyStreakAlert bool      `json:"daily_streak_alert" bson:"daily_streak_alert"`
	UpdatedAt        time.Time `json:"updated_at" bson:"updated_at"`
}

func defaultUserSettings(uid string) UserSettingsDoc {
	return UserSettingsDoc{
		UserUID:          uid,
		DefaultSpeed:     "1.0x",
		SubtitleDefault:  "[FR / EN]",
		AutoAdvance:      true,
		VideoQuality:     "1080p (Full HD)",
		WeeklyGoalHours:  4.0,
		NewLessonAlert:   true,
		DailyStreakAlert: true,
		UpdatedAt:        time.Now().UTC(),
	}
}

func (h *SettingsHandler) ensureIndexes() {
	if h.storage == nil || h.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	_, _ = h.storage.Mongo.Collection(userSettingsColl).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_uid", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("idx_user_settings_uid_unique"),
	})
}

func (h *SettingsHandler) resolveUID(c *gin.Context) (string, bool) {
	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	uid = strings.TrimSpace(uid)
	if uid == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Unauthorized"})
		return "", false
	}
	return uid, true
}

// GetSettings returns the authenticated user's video, study goals, alerts, and MFA status.
// GET /api/v1/settings
func (h *SettingsHandler) GetSettings(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	settings := defaultUserSettings(uid)
	_ = h.storage.Mongo.Collection(userSettingsColl).FindOne(ctx, bson.M{"user_uid": uid}).Decode(&settings)

	var mfaEnabled bool
	userFilter := bson.M{"uid": uid}
	if oid, err := primitive.ObjectIDFromHex(uid); err == nil {
		userFilter = bson.M{"$or": []bson.M{{"_id": oid}, {"uid": uid}}}
	}
	var user models.User
	if err := h.storage.Mongo.Collection("users").FindOne(ctx, userFilter).Decode(&user); err == nil {
		mfaEnabled = user.MFAEnabled
	}

	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"settings":    settings,
		"mfa_enabled": mfaEnabled,
	})
}

// UpdateSettings saves partial or full updates for video settings, study goals, and alerts.
// PUT /api/v1/settings
func (h *SettingsHandler) UpdateSettings(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		DefaultSpeed     *string  `json:"default_speed"`
		SubtitleDefault  *string  `json:"subtitle_default"`
		AutoAdvance      *bool    `json:"auto_advance"`
		VideoQuality     *string  `json:"video_quality"`
		WeeklyGoalHours  *float64 `json:"weekly_goal_hours"`
		NewLessonAlert   *bool    `json:"new_lesson_alert"`
		DailyStreakAlert *bool    `json:"daily_streak_alert"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid settings payload"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// Load existing or default first so partial updates preserve all other tabs
	current := defaultUserSettings(uid)
	_ = h.storage.Mongo.Collection(userSettingsColl).FindOne(ctx, bson.M{"user_uid": uid}).Decode(&current)

	if req.DefaultSpeed != nil && strings.TrimSpace(*req.DefaultSpeed) != "" {
		current.DefaultSpeed = strings.TrimSpace(*req.DefaultSpeed)
	}
	if req.SubtitleDefault != nil && strings.TrimSpace(*req.SubtitleDefault) != "" {
		current.SubtitleDefault = strings.TrimSpace(*req.SubtitleDefault)
	}
	if req.AutoAdvance != nil {
		current.AutoAdvance = *req.AutoAdvance
	}
	if req.VideoQuality != nil && strings.TrimSpace(*req.VideoQuality) != "" {
		current.VideoQuality = strings.TrimSpace(*req.VideoQuality)
	}
	if req.WeeklyGoalHours != nil {
		if *req.WeeklyGoalHours < 0.5 || *req.WeeklyGoalHours > 40 {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Weekly goal hours must be between 0.5 and 40"})
			return
		}
		current.WeeklyGoalHours = *req.WeeklyGoalHours
	}
	if req.NewLessonAlert != nil {
		current.NewLessonAlert = *req.NewLessonAlert
	}
	if req.DailyStreakAlert != nil {
		current.DailyStreakAlert = *req.DailyStreakAlert
	}
	current.UserUID = uid
	current.UpdatedAt = time.Now().UTC()

	_, err := h.storage.Mongo.Collection(userSettingsColl).UpdateOne(
		ctx,
		bson.M{"user_uid": uid},
		bson.M{"$set": current},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save settings to database"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"message":  "Settings saved",
		"settings": current,
	})
}
