package handlers

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type LeaderboardHandler struct {
	storage *database.Storage
}

func NewLeaderboardHandler(storage *database.Storage) *LeaderboardHandler {
	return &LeaderboardHandler{storage: storage}
}

type LeaderboardEntry struct {
	Rank                 int         `json:"rank" bson:"-"`
	UID                  string      `json:"uid" bson:"uid"`
	Name                 string      `json:"name" bson:"name"`
	Email                string      `json:"email,omitempty" bson:"email,omitempty"`
	CourseTitle          string      `json:"course_title,omitempty" bson:"course_title,omitempty"`
	Level                string      `json:"level,omitempty" bson:"level,omitempty"`
	Track                string      `json:"track,omitempty" bson:"track,omitempty"`
	Avatar               string      `json:"avatar,omitempty" bson:"avatar,omitempty"`
	AssessmentScore      float64     `json:"assessment_score" bson:"assessment_score"`
	AssessmentsCompleted int         `json:"assessments_completed" bson:"assessments_completed"`
	TotalAssessments     int         `json:"total_assessments" bson:"total_assessments"`
	XP                   int         `json:"xp,omitempty" bson:"xp,omitempty"`
	StreakDays           int         `json:"streak_days,omitempty" bson:"streak_days,omitempty"`
	LessonsCompleted     int         `json:"lessons_completed,omitempty" bson:"lessons_completed,omitempty"`
	UpdatedAt            interface{} `json:"updated_at,omitempty" bson:"updated_at,omitempty"`
}

type leaderboardSettingsDoc struct {
	ID        string    `bson:"_id"`
	Enabled   bool      `bson:"enabled"`
	UpdatedBy string    `bson:"updated_by,omitempty"`
	UpdatedAt time.Time `bson:"updated_at"`
}

type globalSettingsDoc struct {
	ID                 string `bson:"_id"`
	LeaderboardEnabled *bool  `bson:"leaderboard_enabled"`
}

func (h *LeaderboardHandler) leaderDB() *mongo.Database {
	if h.storage != nil && h.storage.LeaderDB != nil {
		return h.storage.LeaderDB
	}
	if h.storage != nil {
		return h.storage.Mongo
	}
	return nil
}

func (h *LeaderboardHandler) isLeaderboardEnabled(ctx context.Context, db *mongo.Database) bool {
	// 1. Check fledgemaster admin global_config in primary MongoDB (settings collection)
	if h.storage != nil && h.storage.Mongo != nil {
		var globalCfg globalSettingsDoc
		err := h.storage.Mongo.Collection("settings").FindOne(ctx, bson.M{"_id": "global_config"}).Decode(&globalCfg)
		if err == nil && globalCfg.LeaderboardEnabled != nil {
			return *globalCfg.LeaderboardEnabled
		}
	}

	// 2. Fallback to LeaderDB leaderboard_settings collection
	if db != nil {
		var doc leaderboardSettingsDoc
		err := db.Collection("leaderboard_settings").FindOne(ctx, bson.M{"_id": "global"}).Decode(&doc)
		if err == nil {
			return doc.Enabled
		}
	}

	// Default to enabled when no admin override exists yet
	return true
}

// GetStatus returns whether the leaderboard is enabled or disabled by admin (fledgemaster).
// GET /api/v1/leaderboard/status
func (h *LeaderboardHandler) GetStatus(c *gin.Context) {
	db := h.leaderDB()
	if db == nil {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"enabled": true,
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	enabled := h.isLeaderboardEnabled(ctx, db)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"enabled": enabled,
	})
}

type toggleLeaderboardReq struct {
	Enabled   *bool  `json:"enabled"`
	Status    string `json:"status"`
	UpdatedBy string `json:"updated_by"`
}

// SetStatus enables or disables the leaderboard from admin (fledgemaster).
// POST /api/v1/leaderboard/status or POST /api/v1/leaderboard/toggle
func (h *LeaderboardHandler) SetStatus(c *gin.Context) {
	db := h.leaderDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Leaderboard database is unavailable",
		})
		return
	}

	var req toggleLeaderboardReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Invalid request payload",
		})
		return
	}

	var enabled bool
	if req.Enabled != nil {
		enabled = *req.Enabled
	} else {
		switch strings.ToLower(strings.TrimSpace(req.Status)) {
		case "enable", "enabled", "true", "show", "1":
			enabled = true
		case "disable", "disabled", "false", "hide", "0":
			enabled = false
		default:
			c.JSON(http.StatusBadRequest, gin.H{
				"success": false,
				"error":   "Provide enabled (boolean) or status (enabled/disabled)",
			})
			return
		}
	}

	updatedBy := strings.TrimSpace(req.UpdatedBy)
	if updatedBy == "" {
		updatedBy = "fledgemaster-admin"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	update := bson.M{
		"$set": bson.M{
			"enabled":    enabled,
			"updated_by": updatedBy,
			"updated_at": time.Now().UTC(),
		},
	}
	opts := options.Update().SetUpsert(true)
	if _, err := db.Collection("leaderboard_settings").UpdateOne(ctx, bson.M{"_id": "global"}, update, opts); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to update leaderboard visibility",
		})
		return
	}

	if h.storage != nil && h.storage.Mongo != nil {
		_, _ = h.storage.Mongo.Collection("settings").UpdateOne(
			ctx,
			bson.M{"_id": "global_config"},
			bson.M{"$set": bson.M{"leaderboard_enabled": enabled, "updated_at": time.Now().UTC()}},
			opts,
		)
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"enabled": enabled,
		"status":  map[bool]string{true: "enabled", false: "disabled"}[enabled],
	})
}

// GetLeaderboard returns ranked learner entries from the MongoDB leaderboard collection.
// GET /api/v1/leaderboard?track=all&limit=50&uid=...
func (h *LeaderboardHandler) GetLeaderboard(c *gin.Context) {
	db := h.leaderDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Leaderboard database is unavailable",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.isLeaderboardEnabled(ctx, db) {
		c.JSON(http.StatusOK, gin.H{
			"success":     true,
			"enabled":     false,
			"entries":     []LeaderboardEntry{},
			"currentUser": nil,
			"total":       0,
		})
		return
	}

	track := strings.ToLower(strings.TrimSpace(c.Query("track")))
	uid := strings.TrimSpace(c.Query("uid"))
	limit := int64(50)
	if rawLimit := c.Query("limit"); rawLimit != "" {
		if parsed, err := strconv.ParseInt(rawLimit, 10, 64); err == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}

	filter := bson.M{}
	if track != "" && track != "all" {
		regex := primitive.Regex{Pattern: track, Options: "i"}
		filter["$or"] = []bson.M{
			{"track": regex},
			{"course_title": regex},
			{"level": regex},
		}
		if track == "japanese" {
			filter["$or"] = append(filter["$or"].([]bson.M), bson.M{"level": primitive.Regex{Pattern: "JLPT", Options: "i"}})
		} else if track == "french" {
			filter["$or"] = append(filter["$or"].([]bson.M), bson.M{"level": primitive.Regex{Pattern: "DELF|CEFR", Options: "i"}})
		} else if track == "german" {
			filter["$or"] = append(filter["$or"].([]bson.M), bson.M{"level": primitive.Regex{Pattern: "Goethe", Options: "i"}})
		}
	}

	coll := db.Collection("leaderboard")
	findOpts := options.Find().
		SetSort(bson.D{
			{Key: "assessment_score", Value: -1},
			{Key: "assessments_completed", Value: -1},
			{Key: "xp", Value: -1},
			{Key: "updated_at", Value: 1},
		}).
		SetLimit(limit)

	cursor, err := coll.Find(ctx, filter, findOpts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to fetch leaderboard entries",
		})
		return
	}
	defer cursor.Close(ctx)

	entries := make([]LeaderboardEntry, 0)
	var currentUser *LeaderboardEntry
	rank := 1
	for cursor.Next(ctx) {
		var entry LeaderboardEntry
		if err := cursor.Decode(&entry); err != nil {
			continue
		}
		entry.Rank = rank
		if uid != "" && entry.UID == uid {
			copyEntry := entry
			currentUser = &copyEntry
		}
		entries = append(entries, entry)
		rank++
	}

	if err := cursor.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to read leaderboard results",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":     true,
		"enabled":     true,
		"entries":     entries,
		"currentUser": currentUser,
		"total":       len(entries),
	})
}

type syncLeaderboardReq struct {
	UID                  string  `json:"uid" binding:"required"`
	Name                 string  `json:"name"`
	Email                string  `json:"email"`
	CourseTitle          string  `json:"course_title"`
	Level                string  `json:"level"`
	Track                string  `json:"track"`
	Avatar               string  `json:"avatar"`
	AssessmentScore      float64 `json:"assessment_score"`
	AssessmentsCompleted int     `json:"assessments_completed"`
	TotalAssessments     int     `json:"total_assessments"`
	XP                   int     `json:"xp"`
	StreakDays           int     `json:"streak_days"`
	LessonsCompleted     int     `json:"lessons_completed"`
}

// SyncScore upserts a learner's score/progress into the MongoDB leaderboard collection.
// POST /api/v1/leaderboard/sync
func (h *LeaderboardHandler) SyncScore(c *gin.Context) {
	db := h.leaderDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Leaderboard database is unavailable",
		})
		return
	}

	var req syncLeaderboardReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Invalid leaderboard sync payload",
		})
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "Learner"
	}
	now := time.Now().UTC()

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	setFields := bson.M{
		"name":       name,
		"updated_at": now,
	}
	if req.Email != "" {
		setFields["email"] = req.Email
	}
	if req.CourseTitle != "" {
		setFields["course_title"] = req.CourseTitle
	}
	if req.Level != "" {
		setFields["level"] = req.Level
	}
	if req.Track != "" {
		setFields["track"] = strings.ToLower(strings.TrimSpace(req.Track))
	}
	if req.Avatar != "" {
		setFields["avatar"] = req.Avatar
	}
	if req.TotalAssessments > 0 {
		setFields["total_assessments"] = req.TotalAssessments
	}

	coll := db.Collection("leaderboard")
	update := bson.M{
		"$set": setFields,
		"$max": bson.M{
			"assessment_score":      req.AssessmentScore,
			"assessments_completed": req.AssessmentsCompleted,
			"xp":                    req.XP,
			"streak_days":           req.StreakDays,
			"lessons_completed":     req.LessonsCompleted,
		},
		"$setOnInsert": bson.M{
			"uid": req.UID,
		},
	}

	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)

	var updated LeaderboardEntry
	if err := coll.FindOneAndUpdate(ctx, bson.M{"uid": req.UID}, update, opts).Decode(&updated); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to sync leaderboard entry",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"entry":   updated,
	})
}
