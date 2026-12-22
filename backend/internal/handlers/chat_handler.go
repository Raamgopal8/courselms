package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	chatSettingsColl      = "chat_settings"
	aiChatMessagesColl    = "ai_chat_messages"
	tutorChatMessagesColl = "tutor_chat_messages"
)

type ChatHandler struct {
	storage *database.Storage
}

func NewChatHandler(storage *database.Storage) *ChatHandler {
	h := &ChatHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type chatGlobalConfigDoc struct {
	ID               string `bson:"_id"`
	AIChatEnabled    *bool  `bson:"ai_chat_enabled"`
	TutorChatEnabled *bool  `bson:"tutor_chat_enabled"`
}

type chatSettingsDoc struct {
	ID               string    `bson:"_id"`
	AIChatEnabled    bool      `bson:"ai_chat_enabled"`
	TutorChatEnabled bool      `bson:"tutor_chat_enabled"`
	UpdatedBy        string    `bson:"updated_by,omitempty"`
	UpdatedAt        time.Time `bson:"updated_at"`
}

type AIChatMessage struct {
	ID          primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID     string             `json:"user_uid" bson:"user_uid"`
	UserName    string             `json:"user_name" bson:"user_name"`
	CourseTitle string             `json:"course_title,omitempty" bson:"course_title,omitempty"`
	Question    string             `json:"question" bson:"question"`
	Answer      string             `json:"answer" bson:"answer"`
	CreatedAt   time.Time          `json:"created_at" bson:"created_at"`
}

type TutorChatMessage struct {
	ID          primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID     string             `json:"user_uid" bson:"user_uid"`
	UserName    string             `json:"user_name" bson:"user_name"`
	CourseTitle string             `json:"course_title,omitempty" bson:"course_title,omitempty"`
	Question    string             `json:"question" bson:"question"`
	TutorReply  string             `json:"tutor_reply,omitempty" bson:"tutor_reply,omitempty"`
	TutorName   string             `json:"tutor_name,omitempty" bson:"tutor_name,omitempty"`
	Status      string             `json:"status" bson:"status"` // pending | answered
	CreatedAt   time.Time          `json:"created_at" bson:"created_at"`
	AnsweredAt  *time.Time         `json:"answered_at,omitempty" bson:"answered_at,omitempty"`
}

func (h *ChatHandler) ensureIndexes() {
	if h.storage == nil || h.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	_, _ = h.storage.Mongo.Collection(aiChatMessagesColl).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_uid", Value: 1}, {Key: "created_at", Value: -1}},
		Options: options.Index().SetName("idx_ai_chat_user_created"),
	})
	_, _ = h.storage.Mongo.Collection(tutorChatMessagesColl).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_uid", Value: 1}, {Key: "created_at", Value: -1}},
		Options: options.Index().SetName("idx_tutor_chat_user_created"),
	})
}

func (h *ChatHandler) resolveUser(c *gin.Context) (string, string, bool) {
	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	uid = strings.TrimSpace(uid)
	if uid == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Unauthorized"})
		return "", "", false
	}
	nameVal, _ := c.Get("name")
	name, _ := nameVal.(string)
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Learner"
	}
	return uid, name, true
}

func (h *ChatHandler) getChatFlags(ctx context.Context) (bool, bool) {
	aiEnabled := true
	tutorEnabled := true
	if h.storage == nil || h.storage.Mongo == nil {
		return aiEnabled, tutorEnabled
	}

	// 1. Check fledgemaster admin global_config in settings collection
	var globalCfg chatGlobalConfigDoc
	if err := h.storage.Mongo.Collection("settings").FindOne(ctx, bson.M{"_id": "global_config"}).Decode(&globalCfg); err == nil {
		if globalCfg.AIChatEnabled != nil {
			aiEnabled = *globalCfg.AIChatEnabled
		}
		if globalCfg.TutorChatEnabled != nil {
			tutorEnabled = *globalCfg.TutorChatEnabled
		}
		if globalCfg.AIChatEnabled != nil && globalCfg.TutorChatEnabled != nil {
			return aiEnabled, tutorEnabled
		}
	}

	// 2. Fallback to chat_settings collection
	var doc chatSettingsDoc
	if err := h.storage.Mongo.Collection(chatSettingsColl).FindOne(ctx, bson.M{"_id": "global"}).Decode(&doc); err == nil {
		if globalCfg.AIChatEnabled == nil {
			aiEnabled = doc.AIChatEnabled
		}
		if globalCfg.TutorChatEnabled == nil {
			tutorEnabled = doc.TutorChatEnabled
		}
	}

	return aiEnabled, tutorEnabled
}

func parseBooleanToggle(enabledPtr *bool, statusStr string) (bool, bool) {
	if enabledPtr != nil {
		return *enabledPtr, true
	}
	switch strings.ToLower(strings.TrimSpace(statusStr)) {
	case "enable", "enabled", "true", "show", "1":
		return true, true
	case "disable", "disabled", "false", "hide", "0":
		return false, true
	default:
		return false, false
	}
}

func (h *ChatHandler) persistChatFlag(ctx context.Context, field string, value bool, updatedBy string) error {
	if updatedBy == "" {
		updatedBy = "fledgemaster-admin"
	}
	now := time.Now().UTC()
	opts := options.Update().SetUpsert(true)

	if _, err := h.storage.Mongo.Collection(chatSettingsColl).UpdateOne(
		ctx,
		bson.M{"_id": "global"},
		bson.M{"$set": bson.M{field: value, "updated_by": updatedBy, "updated_at": now}},
		opts,
	); err != nil {
		return err
	}

	_, err := h.storage.Mongo.Collection("settings").UpdateOne(
		ctx,
		bson.M{"_id": "global_config"},
		bson.M{"$set": bson.M{field: value, "updated_at": now}},
		opts,
	)
	return err
}

// GetStatus returns boolean operation status for AI Chat and Tutor Chat.
// GET /api/v1/chat/status
func (h *ChatHandler) GetStatus(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	aiEnabled, tutorEnabled := h.getChatFlags(ctx)
	c.JSON(http.StatusOK, gin.H{
		"success":            true,
		"ai_chat_enabled":    aiEnabled,
		"tutor_chat_enabled": tutorEnabled,
	})
}

type toggleSingleChatReq struct {
	Enabled   *bool  `json:"enabled"`
	Status    string `json:"status"`
	UpdatedBy string `json:"updated_by"`
}

// SetAIChatStatus enables or disables AI Chat from fledgemaster admin.
// POST /api/v1/admin/chat/ai/status
func (h *ChatHandler) SetAIChatStatus(c *gin.Context) {
	h.setSingleChatStatus(c, "ai_chat_enabled", "AI chat")
}

// SetTutorChatStatus enables or disables Tutor Chat from fledgemaster admin.
// POST /api/v1/admin/chat/tutor/status
func (h *ChatHandler) SetTutorChatStatus(c *gin.Context) {
	h.setSingleChatStatus(c, "tutor_chat_enabled", "Tutor chat")
}

func (h *ChatHandler) setSingleChatStatus(c *gin.Context, field, label string) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	var req toggleSingleChatReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid request payload"})
		return
	}

	enabled, valid := parseBooleanToggle(req.Enabled, req.Status)
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Provide enabled (boolean) or status (enabled/disabled)"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	if err := h.persistChatFlag(ctx, field, enabled, strings.TrimSpace(req.UpdatedBy)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update " + label + " status"})
		return
	}

	aiEnabled, tutorEnabled := h.getChatFlags(ctx)
	c.JSON(http.StatusOK, gin.H{
		"success":            true,
		"enabled":            enabled,
		"status":             map[bool]string{true: "enabled", false: "disabled"}[enabled],
		"ai_chat_enabled":    aiEnabled,
		"tutor_chat_enabled": tutorEnabled,
	})
}

// SetChatStatus updates either or both boolean flags in one request.
// POST /api/v1/admin/chat/status
func (h *ChatHandler) SetChatStatus(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	var req struct {
		AIChatEnabled    *bool  `json:"ai_chat_enabled"`
		TutorChatEnabled *bool  `json:"tutor_chat_enabled"`
		UpdatedBy        string `json:"updated_by"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.AIChatEnabled == nil && req.TutorChatEnabled == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Provide ai_chat_enabled and/or tutor_chat_enabled"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	updatedBy := strings.TrimSpace(req.UpdatedBy)
	if req.AIChatEnabled != nil {
		if err := h.persistChatFlag(ctx, "ai_chat_enabled", *req.AIChatEnabled, updatedBy); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update AI chat status"})
			return
		}
	}
	if req.TutorChatEnabled != nil {
		if err := h.persistChatFlag(ctx, "tutor_chat_enabled", *req.TutorChatEnabled, updatedBy); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update Tutor chat status"})
			return
		}
	}

	aiEnabled, tutorEnabled := h.getChatFlags(ctx)
	c.JSON(http.StatusOK, gin.H{
		"success":            true,
		"ai_chat_enabled":    aiEnabled,
		"tutor_chat_enabled": tutorEnabled,
	})
}

// GetMessages returns persisted AI & Tutor Q&A messages for the authenticated user.
// GET /api/v1/chat/messages
func (h *ChatHandler) GetMessages(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	aiEnabled, tutorEnabled := h.getChatFlags(ctx)
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(30)

	aiMessages := make([]AIChatMessage, 0)
	if cur, err := h.storage.Mongo.Collection(aiChatMessagesColl).Find(ctx, bson.M{"user_uid": uid}, opts); err == nil {
		defer cur.Close(ctx)
		for cur.Next(ctx) {
			var m AIChatMessage
			if cur.Decode(&m) == nil {
				aiMessages = append(aiMessages, m)
			}
		}
	}

	tutorMessages := make([]TutorChatMessage, 0)
	if cur, err := h.storage.Mongo.Collection(tutorChatMessagesColl).Find(ctx, bson.M{"user_uid": uid}, opts); err == nil {
		defer cur.Close(ctx)
		for cur.Next(ctx) {
			var m TutorChatMessage
			if cur.Decode(&m) == nil {
				tutorMessages = append(tutorMessages, m)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":            true,
		"ai_chat_enabled":    aiEnabled,
		"tutor_chat_enabled": tutorEnabled,
		"ai_messages":        aiMessages,
		"tutor_messages":     tutorMessages,
	})
}

// PostAIChat submits a question to the AI assistant if ai_chat_enabled is true.
// POST /api/v1/chat/ai
func (h *ChatHandler) PostAIChat(c *gin.Context) {
	uid, userName, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	aiEnabled, _ := h.getChatFlags(ctx)
	if !aiEnabled {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "AI chat is currently disabled by admin"})
		return
	}

	var req struct {
		Question    string `json:"question"`
		CourseTitle string `json:"course_title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Question) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "question is required"})
		return
	}

	question := strings.TrimSpace(req.Question)
	courseTitle := strings.TrimSpace(req.CourseTitle)
	answer := "Great question! Review your current lesson notes and practice examples for \"" + question + "\". Break the sentence into subject, verb tense, and context clues to verify usage."
	if courseTitle != "" {
		answer = "For " + courseTitle + ": " + answer
	}

	doc := AIChatMessage{
		ID:          primitive.NewObjectID(),
		UserUID:     uid,
		UserName:    userName,
		CourseTitle: courseTitle,
		Question:    question,
		Answer:      answer,
		CreatedAt:   time.Now().UTC(),
	}

	if _, err := h.storage.Mongo.Collection(aiChatMessagesColl).InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save AI chat message"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"success": true, "message": doc})
}

// PostTutorChat submits a question to a human tutor if tutor_chat_enabled is true.
// POST /api/v1/chat/tutor
func (h *ChatHandler) PostTutorChat(c *gin.Context) {
	uid, userName, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	_, tutorEnabled := h.getChatFlags(ctx)
	if !tutorEnabled {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Tutor chat is currently disabled by admin"})
		return
	}

	var req struct {
		Question    string `json:"question"`
		CourseTitle string `json:"course_title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Question) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "question is required"})
		return
	}

	doc := TutorChatMessage{
		ID:          primitive.NewObjectID(),
		UserUID:     uid,
		UserName:    userName,
		CourseTitle: strings.TrimSpace(req.CourseTitle),
		Question:    strings.TrimSpace(req.Question),
		Status:      "pending",
		CreatedAt:   time.Now().UTC(),
	}

	if _, err := h.storage.Mongo.Collection(tutorChatMessagesColl).InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save tutor question"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"success": true, "message": doc})
}

// ReplyTutorChat allows a tutor/admin to reply to a pending tutor question.
// POST /api/v1/admin/chat/tutor/:id/reply
func (h *ChatHandler) ReplyTutorChat(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}
	msgID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid message ID"})
		return
	}

	var req struct {
		Reply     string `json:"reply"`
		TutorName string `json:"tutor_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reply) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "reply is required"})
		return
	}

	tutorName := strings.TrimSpace(req.TutorName)
	if tutorName == "" {
		tutorName = "Course Tutor"
	}
	now := time.Now().UTC()

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := h.storage.Mongo.Collection(tutorChatMessagesColl).UpdateByID(ctx, msgID, bson.M{
		"$set": bson.M{
			"tutor_reply": strings.TrimSpace(req.Reply),
			"tutor_name":  tutorName,
			"status":      "answered",
			"answered_at": &now,
		},
	})
	if err != nil || res.MatchedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Tutor question not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Reply saved"})
}
