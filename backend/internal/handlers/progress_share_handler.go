package handlers

import (
	"context"
	"encoding/json"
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

const (
	progressSharesColl = "progress_shares"
	progressPrefsColl  = "progress_share_preferences"
	snapshotCacheTTL   = 60 * time.Second
	maxShareMessageLen = 280
)

var allowedKudosEmojis = map[string]string{
	"clap": "👏",
	"fire": "🔥",
	"star": "⭐",
}

type ProgressShareHandler struct {
	storage *database.Storage
}

func NewProgressShareHandler(storage *database.Storage) *ProgressShareHandler {
	h := &ProgressShareHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type ProgressVisibility struct {
	Courses          bool `json:"courses" bson:"courses"`
	ProgressPercent  bool `json:"progress_percent" bson:"progress_percent"`
	LessonsCompleted bool `json:"lessons_completed" bson:"lessons_completed"`
	StreakDays       bool `json:"streak_days" bson:"streak_days"`
	AssessmentScore  bool `json:"assessment_score" bson:"assessment_score"`
}

func defaultProgressVisibility() ProgressVisibility {
	return ProgressVisibility{
		Courses:          true,
		ProgressPercent:  true,
		LessonsCompleted: true,
		StreakDays:       true,
		AssessmentScore:  false,
	}
}

type SharedCourseMetric struct {
	ID       string `json:"id" bson:"id"`
	Title    string `json:"title" bson:"title"`
	Progress int    `json:"progress" bson:"progress"`
}

type ProgressSnapshot struct {
	Courses          []SharedCourseMetric `json:"courses" bson:"courses"`
	ProgressPercent  int                  `json:"progress_percent" bson:"progress_percent"`
	LessonsCompleted int                  `json:"lessons_completed" bson:"lessons_completed"`
	StreakDays       int                  `json:"streak_days" bson:"streak_days"`
	AverageScore     float64              `json:"average_score" bson:"average_score"`
	CapturedAt       time.Time            `json:"captured_at" bson:"captured_at"`
}

type ProgressKudos struct {
	UID       string    `json:"uid" bson:"uid"`
	Name      string    `json:"name" bson:"name"`
	Emoji     string    `json:"emoji" bson:"emoji"` // clap | fire | star
	CreatedAt time.Time `json:"created_at" bson:"created_at"`
}

type ProgressShareDoc struct {
	ID            primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	OwnerUID      string             `json:"owner_uid" bson:"owner_uid"`
	OwnerName     string             `json:"owner_name" bson:"owner_name"`
	TargetType    string             `json:"target_type" bson:"target_type"` // friend | group
	TargetID      string             `json:"target_id" bson:"target_id"`
	TargetName    string             `json:"target_name" bson:"target_name"`
	RecipientUIDs []string           `json:"recipient_uids" bson:"recipient_uids"`
	Mode          string             `json:"mode" bson:"mode"` // live | snapshot
	Visibility    ProgressVisibility `json:"visibility" bson:"visibility"`
	Snapshot      ProgressSnapshot   `json:"snapshot" bson:"snapshot"`
	Message       string             `json:"message,omitempty" bson:"message,omitempty"`
	Kudos         []ProgressKudos    `json:"kudos" bson:"kudos"`
	Status        string             `json:"status" bson:"status"` // active | revoked
	ExpiresAt     *time.Time         `json:"expires_at,omitempty" bson:"expires_at,omitempty"`
	CreatedAt     time.Time          `json:"created_at" bson:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at" bson:"updated_at"`
}

type ProgressSharePreferencesDoc struct {
	UserUID           string             `json:"user_uid" bson:"user_uid"`
	DefaultMode       string             `json:"default_mode" bson:"default_mode"` // live | snapshot
	DefaultVisibility ProgressVisibility `json:"default_visibility" bson:"default_visibility"`
	UpdatedAt         time.Time          `json:"updated_at" bson:"updated_at"`
}

func (h *ProgressShareHandler) ensureIndexes() {
	if h.storage == nil || h.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	sharesColl := h.storage.Mongo.Collection(progressSharesColl)
	_, _ = sharesColl.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "owner_uid", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}},
			Options: options.Index().SetName("idx_progress_shares_owner"),
		},
		{
			Keys:    bson.D{{Key: "recipient_uids", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}},
			Options: options.Index().SetName("idx_progress_shares_recipients"),
		},
		{
			Keys:    bson.D{{Key: "owner_uid", Value: 1}, {Key: "target_type", Value: 1}, {Key: "target_id", Value: 1}, {Key: "status", Value: 1}},
			Options: options.Index().SetName("idx_progress_shares_target"),
		},
		{
			Keys:    bson.D{{Key: "expires_at", Value: 1}},
			Options: options.Index().SetName("idx_progress_shares_expiry"),
		},
	})

	_, _ = h.storage.Mongo.Collection(progressPrefsColl).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_uid", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("idx_progress_prefs_user_unique"),
	})
}

func (h *ProgressShareHandler) resolveUser(c *gin.Context) (string, string, bool) {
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
	return uid, name, true
}

func (h *ProgressShareHandler) lookupUserName(ctx context.Context, userUID, fallback string) string {
	if fallback != "" {
		return fallback
	}
	var user models.User
	filter := bson.M{"uid": userUID}
	if oid, err := primitive.ObjectIDFromHex(userUID); err == nil {
		filter = bson.M{"$or": []bson.M{{"_id": oid}, {"uid": userUID}}}
	}
	if err := h.storage.Mongo.Collection("users").FindOne(ctx, filter).Decode(&user); err == nil && strings.TrimSpace(user.Name) != "" {
		return strings.TrimSpace(user.Name)
	}
	return "Learner"
}

func (h *ProgressShareHandler) buildUserProgressSnapshot(ctx context.Context, userUID string) ProgressSnapshot {
	cacheKey := "progress_snapshot:" + userUID
	if h.storage.Redis != nil {
		if cached, err := h.storage.Redis.Get(ctx, cacheKey).Result(); err == nil && cached != "" {
			var snap ProgressSnapshot
			if json.Unmarshal([]byte(cached), &snap) == nil {
				return snap
			}
		}
	}

	snap := ProgressSnapshot{
		Courses:    make([]SharedCourseMetric, 0),
		CapturedAt: time.Now().UTC(),
	}
	seenTitles := make(map[string]bool)

	var user models.User
	userLookup := bson.M{"uid": userUID}
	if oid, err := primitive.ObjectIDFromHex(userUID); err == nil {
		userLookup = bson.M{"$or": []bson.M{{"_id": oid}, {"uid": userUID}}}
	}
	_ = h.storage.Mongo.Collection("users").FindOne(ctx, userLookup).Decode(&user)

	enrolledTokens := make([]string, 0)
	for _, alloc := range user.Allocations {
		t := strings.TrimSpace(alloc)
		if t != "" && t != "recorded" && t != "batch" && t != "personal" {
			enrolledTokens = append(enrolledTokens, t)
		}
	}

	if h.storage.CourseDataDB != nil && len(enrolledTokens) > 0 {
		courseFilter := bson.M{
			"$or": []bson.M{
				{"course_id": bson.M{"$in": enrolledTokens}},
				{"slug": bson.M{"$in": enrolledTokens}},
				{"title": bson.M{"$in": enrolledTokens}},
			},
		}
		cur, err := h.storage.CourseDataDB.Collection("courses").Find(ctx, courseFilter, options.Find().SetLimit(20))
		if err == nil {
			defer cur.Close(ctx)
			for cur.Next(ctx) {
				var courseDoc bson.M
				if err := cur.Decode(&courseDoc); err == nil {
					title, _ := courseDoc["title"].(string)
					if title != "" && !seenTitles[title] {
						seenTitles[title] = true
						idStr, _ := courseDoc["course_id"].(string)
						snap.Courses = append(snap.Courses, SharedCourseMetric{
							ID:       idStr,
							Title:    title,
							Progress: 0,
						})
					}
				}
			}
		}
	}

	if h.storage.LeaderDB != nil {
		var lbEntry LeaderboardEntry
		if err := h.storage.LeaderDB.Collection("leaderboard").FindOne(ctx, bson.M{"uid": userUID}).Decode(&lbEntry); err == nil {
			snap.AverageScore = lbEntry.AssessmentScore
			snap.LessonsCompleted = lbEntry.LessonsCompleted
			if snap.LessonsCompleted == 0 {
				snap.LessonsCompleted = lbEntry.AssessmentsCompleted
			}
			snap.StreakDays = lbEntry.StreakDays
			if lbEntry.TotalAssessments > 0 {
				snap.ProgressPercent = (lbEntry.AssessmentsCompleted * 100) / lbEntry.TotalAssessments
			}
			if lbEntry.CourseTitle != "" && !seenTitles[lbEntry.CourseTitle] {
				snap.Courses = append(snap.Courses, SharedCourseMetric{
					ID:       lbEntry.UID,
					Title:    lbEntry.CourseTitle,
					Progress: snap.ProgressPercent,
				})
			}
		}
	}

	if h.storage.Redis != nil {
		if encoded, err := json.Marshal(snap); err == nil {
			_ = h.storage.Redis.Set(ctx, cacheKey, string(encoded), snapshotCacheTTL).Err()
		}
	}

	return snap
}

func redactMetrics(snap ProgressSnapshot, vis ProgressVisibility) gin.H {
	out := gin.H{
		"captured_at": snap.CapturedAt,
	}
	if vis.Courses {
		out["courses"] = snap.Courses
	}
	if vis.ProgressPercent {
		out["progress_percent"] = snap.ProgressPercent
	}
	if vis.LessonsCompleted {
		out["lessons_completed"] = snap.LessonsCompleted
	}
	if vis.StreakDays {
		out["streak_days"] = snap.StreakDays
	}
	if vis.AssessmentScore {
		out["average_score"] = snap.AverageScore
	}
	return out
}

func parseExpiresInDays(days int) *time.Time {
	if days <= 0 {
		return nil
	}
	t := time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour)
	return &t
}

func normalizeMode(mode string) string {
	if strings.ToLower(strings.TrimSpace(mode)) == "snapshot" {
		return "snapshot"
	}
	return "live"
}

func (h *ProgressShareHandler) isGroupMemberActive(ctx context.Context, groupID, ownerUID, memberUID string) bool {
	oid, err := primitive.ObjectIDFromHex(groupID)
	if err != nil {
		return false
	}
	var grp FriendGroupDoc
	err = h.storage.Mongo.Collection("friend_groups").FindOne(ctx, bson.M{
		"_id":         oid,
		"user_uid":    ownerUID,
		"member_uids": memberUID,
	}).Decode(&grp)
	return err == nil
}

func (h *ProgressShareHandler) formatShareForRecipient(ctx context.Context, doc ProgressShareDoc) gin.H {
	snap := doc.Snapshot
	if doc.Mode == "live" {
		snap = h.buildUserProgressSnapshot(ctx, doc.OwnerUID)
	}
	kudos := doc.Kudos
	if kudos == nil {
		kudos = make([]ProgressKudos, 0)
	}
	return gin.H{
		"id":          doc.ID.Hex(),
		"owner_uid":   doc.OwnerUID,
		"owner_name":  doc.OwnerName,
		"target_type": doc.TargetType,
		"target_id":   doc.TargetID,
		"target_name": doc.TargetName,
		"mode":        doc.Mode,
		"visibility":  doc.Visibility,
		"metrics":     redactMetrics(snap, doc.Visibility),
		"message":     doc.Message,
		"kudos":       kudos,
		"expires_at":  doc.ExpiresAt,
		"created_at":  doc.CreatedAt,
		"updated_at":  doc.UpdatedAt,
	}
}

func (h *ProgressShareHandler) emitNotification(ctx context.Context, recipientUID, notifType, title, message, refID, fromUID, fromName string) {
	if recipientUID == "" || recipientUID == fromUID {
		return
	}
	doc := NotificationDoc{
		ID:          primitive.NewObjectID(),
		UserUID:     recipientUID,
		Type:        notifType,
		Title:       title,
		Message:     message,
		ReferenceID: refID,
		FromUID:     fromUID,
		FromName:    fromName,
		Status:      "info",
		Read:        false,
		CreatedAt:   time.Now().UTC(),
	}
	_, _ = h.storage.Mongo.Collection("notifications").InsertOne(ctx, doc)
}

// GetPreferences returns the user's default progress sharing settings.
// GET /api/v1/friends/progress/preferences
func (h *ProgressShareHandler) GetPreferences(c *gin.Context) {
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

	var prefs ProgressSharePreferencesDoc
	err := h.storage.Mongo.Collection(progressPrefsColl).FindOne(ctx, bson.M{"user_uid": uid}).Decode(&prefs)
	if err != nil {
		prefs = ProgressSharePreferencesDoc{
			UserUID:           uid,
			DefaultMode:       "live",
			DefaultVisibility: defaultProgressVisibility(),
			UpdatedAt:         time.Now().UTC(),
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "preferences": prefs})
}

// UpdatePreferences saves the user's default progress sharing settings.
// PUT /api/v1/friends/progress/preferences
func (h *ProgressShareHandler) UpdatePreferences(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		DefaultMode       string             `json:"default_mode"`
		DefaultVisibility ProgressVisibility `json:"default_visibility"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request payload"})
		return
	}

	now := time.Now().UTC()
	prefs := ProgressSharePreferencesDoc{
		UserUID:           uid,
		DefaultMode:       normalizeMode(req.DefaultMode),
		DefaultVisibility: req.DefaultVisibility,
		UpdatedAt:         now,
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	_, err := h.storage.Mongo.Collection(progressPrefsColl).UpdateOne(
		ctx,
		bson.M{"user_uid": uid},
		bson.M{"$set": prefs},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save preferences"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "preferences": prefs})
}

// ShareProgress creates or updates a progress share to an accepted friend or owned group.
// POST /api/v1/friends/progress/share
func (h *ProgressShareHandler) ShareProgress(c *gin.Context) {
	uid, tokenName, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		TargetType    string              `json:"target_type"`
		TargetID      string              `json:"target_id"`
		Mode          string              `json:"mode"`
		Visibility    *ProgressVisibility `json:"visibility"`
		Message       string              `json:"message"`
		ExpiresInDays int                 `json:"expires_in_days"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request payload"})
		return
	}

	targetType := strings.ToLower(strings.TrimSpace(req.TargetType))
	targetID := strings.TrimSpace(req.TargetID)
	if (targetType != "friend" && targetType != "group") || targetID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "target_type ('friend'|'group') and target_id are required"})
		return
	}

	msg := strings.TrimSpace(req.Message)
	if len(msg) > maxShareMessageLen {
		msg = msg[:maxShareMessageLen]
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	var targetName string
	recipientUIDs := make([]string, 0)

	if targetType == "friend" {
		var friendDoc FriendDoc
		err := h.storage.Mongo.Collection("friends").FindOne(ctx, bson.M{
			"user_uid":   uid,
			"friend_uid": targetID,
		}).Decode(&friendDoc)
		if err != nil {
			c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "You can only share progress with accepted friends"})
			return
		}
		targetName = friendDoc.FriendName
		recipientUIDs = append(recipientUIDs, friendDoc.FriendUID)
	} else {
		oid, err := primitive.ObjectIDFromHex(targetID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid group ID"})
			return
		}
		var grp FriendGroupDoc
		if err := h.storage.Mongo.Collection("friend_groups").FindOne(ctx, bson.M{"_id": oid, "user_uid": uid}).Decode(&grp); err != nil {
			c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Friend group not found or access denied"})
			return
		}
		if len(grp.MemberUIDs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Add at least one friend to this group before sharing"})
			return
		}
		targetName = grp.Name
		recipientUIDs = grp.MemberUIDs
	}

	vis := defaultProgressVisibility()
	if req.Visibility != nil {
		vis = *req.Visibility
	}
	mode := normalizeMode(req.Mode)
	ownerName := h.lookupUserName(ctx, uid, tokenName)
	snap := h.buildUserProgressSnapshot(ctx, uid)
	now := time.Now().UTC()
	expiresAt := parseExpiresInDays(req.ExpiresInDays)

	sharesColl := h.storage.Mongo.Collection(progressSharesColl)
	var existing ProgressShareDoc
	err := sharesColl.FindOne(ctx, bson.M{
		"owner_uid":   uid,
		"target_type": targetType,
		"target_id":   targetID,
		"status":      "active",
	}).Decode(&existing)

	var shareDoc ProgressShareDoc
	if err == nil {
		existing.TargetName = targetName
		existing.RecipientUIDs = recipientUIDs
		existing.Mode = mode
		existing.Visibility = vis
		existing.Snapshot = snap
		existing.Message = msg
		existing.ExpiresAt = expiresAt
		existing.UpdatedAt = now
		_, updErr := sharesColl.UpdateByID(ctx, existing.ID, bson.M{
			"$set": bson.M{
				"owner_name":     ownerName,
				"target_name":    targetName,
				"recipient_uids": recipientUIDs,
				"mode":           mode,
				"visibility":     vis,
				"snapshot":       snap,
				"message":        msg,
				"expires_at":     expiresAt,
				"updated_at":     now,
			},
		})
		if updErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to update progress share"})
			return
		}
		shareDoc = existing
	} else {
		shareDoc = ProgressShareDoc{
			ID:            primitive.NewObjectID(),
			OwnerUID:      uid,
			OwnerName:     ownerName,
			TargetType:    targetType,
			TargetID:      targetID,
			TargetName:    targetName,
			RecipientUIDs: recipientUIDs,
			Mode:          mode,
			Visibility:    vis,
			Snapshot:      snap,
			Message:       msg,
			Kudos:         make([]ProgressKudos, 0),
			Status:        "active",
			ExpiresAt:     expiresAt,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if _, insErr := sharesColl.InsertOne(ctx, shareDoc); insErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to create progress share"})
			return
		}
	}

	notifMsg := ownerName + " shared their learning progress with you."
	if targetType == "group" {
		notifMsg = ownerName + " shared their learning progress with group \"" + targetName + "\"."
	}
	for _, rUID := range recipientUIDs {
		h.emitNotification(ctx, rUID, "progress_shared", "Progress Shared", notifMsg, shareDoc.ID.Hex(), uid, ownerName)
	}

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"message": "Progress shared successfully",
		"share":   shareDoc,
	})
}

// GetOutgoingShares returns progress shares created by the current user.
// GET /api/v1/friends/progress/outgoing
func (h *ProgressShareHandler) GetOutgoingShares(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	statusFilter := strings.ToLower(strings.TrimSpace(c.DefaultQuery("status", "active")))
	filter := bson.M{"owner_uid": uid}
	if statusFilter == "active" || statusFilter == "revoked" {
		filter["status"] = statusFilter
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	opts := options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}).SetLimit(50)
	cur, err := h.storage.Mongo.Collection(progressSharesColl).Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to load shared progress"})
		return
	}
	defer cur.Close(ctx)

	shares := make([]ProgressShareDoc, 0)
	for cur.Next(ctx) {
		var doc ProgressShareDoc
		if err := cur.Decode(&doc); err == nil {
			if doc.Kudos == nil {
				doc.Kudos = make([]ProgressKudos, 0)
			}
			shares = append(shares, doc)
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "shares": shares})
}

// GetSharedWithMe lists active, non-expired progress shares visible to the current user.
// GET /api/v1/friends/progress/shared-with-me
func (h *ProgressShareHandler) GetSharedWithMe(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	now := time.Now().UTC()
	filter := bson.M{
		"recipient_uids": uid,
		"status":         "active",
		"$or": []bson.M{
			{"expires_at": nil},
			{"expires_at": bson.M{"$gt": now}},
		},
	}

	opts := options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}).SetLimit(50)
	cur, err := h.storage.Mongo.Collection(progressSharesColl).Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to load incoming progress shares"})
		return
	}
	defer cur.Close(ctx)

	items := make([]gin.H, 0)
	for cur.Next(ctx) {
		var doc ProgressShareDoc
		if err := cur.Decode(&doc); err != nil {
			continue
		}
		if doc.TargetType == "group" && !h.isGroupMemberActive(ctx, doc.TargetID, doc.OwnerUID, uid) {
			continue
		}
		items = append(items, h.formatShareForRecipient(ctx, doc))
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "shares": items})
}

// GetShareDetail fetches one progress share for the owner or an authorized recipient.
// GET /api/v1/friends/progress/:shareId/detail
func (h *ProgressShareHandler) GetShareDetail(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	shareID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("shareId")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid share ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var doc ProgressShareDoc
	if err := h.storage.Mongo.Collection(progressSharesColl).FindOne(ctx, bson.M{"_id": shareID}).Decode(&doc); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Share not found"})
		return
	}

	if doc.OwnerUID != uid {
		if doc.Status != "active" || (doc.ExpiresAt != nil && doc.ExpiresAt.Before(time.Now().UTC())) {
			c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "This share is no longer active"})
			return
		}
		isRecipient := false
		for _, r := range doc.RecipientUIDs {
			if r == uid {
				isRecipient = true
				break
			}
		}
		if !isRecipient || (doc.TargetType == "group" && !h.isGroupMemberActive(ctx, doc.TargetID, doc.OwnerUID, uid)) {
			c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Access denied"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "share": h.formatShareForRecipient(ctx, doc)})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "share": doc})
}

// UpdateShare allows the owner to edit visibility flags, mode, message, or expiry.
// PATCH /api/v1/friends/progress/:shareId
func (h *ProgressShareHandler) UpdateShare(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	shareID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("shareId")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid share ID"})
		return
	}

	var req struct {
		Mode          *string             `json:"mode"`
		Visibility    *ProgressVisibility `json:"visibility"`
		Message       *string             `json:"message"`
		ExpiresInDays *int                `json:"expires_in_days"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request payload"})
		return
	}

	updates := bson.M{"updated_at": time.Now().UTC()}
	if req.Mode != nil {
		updates["mode"] = normalizeMode(*req.Mode)
	}
	if req.Visibility != nil {
		updates["visibility"] = *req.Visibility
	}
	if req.Message != nil {
		m := strings.TrimSpace(*req.Message)
		if len(m) > maxShareMessageLen {
			m = m[:maxShareMessageLen]
		}
		updates["message"] = m
	}
	if req.ExpiresInDays != nil {
		updates["expires_at"] = parseExpiresInDays(*req.ExpiresInDays)
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := h.storage.Mongo.Collection(progressSharesColl).UpdateOne(
		ctx,
		bson.M{"_id": shareID, "owner_uid": uid, "status": "active"},
		bson.M{"$set": updates},
	)
	if err != nil || res.MatchedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Active share not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Share updated"})
}

// RevokeShare soft-deletes a progress share so recipients immediately lose access.
// DELETE /api/v1/friends/progress/:shareId
func (h *ProgressShareHandler) RevokeShare(c *gin.Context) {
	uid, _, ok := h.resolveUser(c)
	if !ok {
		return
	}
	shareID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("shareId")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid share ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := h.storage.Mongo.Collection(progressSharesColl).UpdateOne(
		ctx,
		bson.M{"_id": shareID, "owner_uid": uid},
		bson.M{"$set": bson.M{"status": "revoked", "updated_at": time.Now().UTC()}},
	)
	if err != nil || res.MatchedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Share not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": "Share revoked"})
}

// SendKudos allows an authorized recipient to toggle a kudos reaction on a shared progress card.
// POST /api/v1/friends/progress/:shareId/kudos
func (h *ProgressShareHandler) SendKudos(c *gin.Context) {
	uid, tokenName, ok := h.resolveUser(c)
	if !ok {
		return
	}
	shareID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("shareId")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid share ID"})
		return
	}

	var req struct {
		Emoji string `json:"emoji"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request payload"})
		return
	}
	emojiKey := strings.ToLower(strings.TrimSpace(req.Emoji))
	emojiChar, validEmoji := allowedKudosEmojis[emojiKey]
	if !validEmoji {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "emoji must be one of: clap, fire, star"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var doc ProgressShareDoc
	if err := h.storage.Mongo.Collection(progressSharesColl).FindOne(ctx, bson.M{
		"_id":            shareID,
		"recipient_uids": uid,
		"status":         "active",
	}).Decode(&doc); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Share not found or access denied"})
		return
	}

	if doc.TargetType == "group" && !h.isGroupMemberActive(ctx, doc.TargetID, doc.OwnerUID, uid) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Access denied"})
		return
	}

	// Toggle if same user + emoji already exists
	updated := make([]ProgressKudos, 0, len(doc.Kudos)+1)
	removed := false
	for _, k := range doc.Kudos {
		if k.UID == uid && k.Emoji == emojiKey {
			removed = true
			continue
		}
		updated = append(updated, k)
	}

	senderName := h.lookupUserName(ctx, uid, tokenName)
	if !removed {
		updated = append(updated, ProgressKudos{
			UID:       uid,
			Name:      senderName,
			Emoji:     emojiKey,
			CreatedAt: time.Now().UTC(),
		})
	}

	_, err = h.storage.Mongo.Collection(progressSharesColl).UpdateByID(ctx, doc.ID, bson.M{
		"$set": bson.M{"kudos": updated, "updated_at": time.Now().UTC()},
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save reaction"})
		return
	}

	if !removed {
		h.emitNotification(
			ctx,
			doc.OwnerUID,
			"progress_kudos",
			"New Kudos!",
			senderName+" sent "+emojiChar+" on your shared progress.",
			doc.ID.Hex(),
			uid,
			senderName,
		)
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"kudos":   updated,
		"toggled": map[string]bool{"added": !removed},
	})
}
