package handlers

import (
	"context"
	"net/http"
	"regexp"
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

type FriendHandler struct {
	storage *database.Storage
}

func NewFriendHandler(storage *database.Storage) *FriendHandler {
	h := &FriendHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type FriendDoc struct {
	ID           primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID      string             `json:"user_uid" bson:"user_uid"`
	FriendUID    string             `json:"friend_uid" bson:"friend_uid"`
	FriendName   string             `json:"friend_name" bson:"friend_name"`
	FriendEmail  string             `json:"friend_email" bson:"friend_email"`
	FriendAvatar string             `json:"friend_avatar,omitempty" bson:"friend_avatar,omitempty"`
	Category     string             `json:"category" bson:"category"`
	CreatedAt    time.Time          `json:"created_at" bson:"created_at"`
}

type FriendGroupMember struct {
	UID   string `json:"uid" bson:"uid"`
	Name  string `json:"name" bson:"name"`
	Email string `json:"email" bson:"email"`
}

type FriendGroupDoc struct {
	ID         primitive.ObjectID  `json:"id" bson:"_id,omitempty"`
	UserUID    string              `json:"user_uid" bson:"user_uid"`
	Name       string              `json:"name" bson:"name"`
	Category   string              `json:"category" bson:"category"`
	MemberUIDs []string            `json:"member_uids" bson:"member_uids"`
	Members    []FriendGroupMember `json:"members" bson:"members"`
	CreatedAt  time.Time           `json:"created_at" bson:"created_at"`
	UpdatedAt  time.Time           `json:"updated_at" bson:"updated_at"`
}

type FriendRequestDoc struct {
	ID        primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	FromUID   string             `json:"from_uid" bson:"from_uid"`
	FromName  string             `json:"from_name" bson:"from_name"`
	FromEmail string             `json:"from_email" bson:"from_email"`
	ToUID     string             `json:"to_uid" bson:"to_uid"`
	ToName    string             `json:"to_name" bson:"to_name"`
	ToEmail   string             `json:"to_email" bson:"to_email"`
	Category  string             `json:"category" bson:"category"`
	Status    string             `json:"status" bson:"status"` // pending | accepted | declined
	CreatedAt time.Time          `json:"created_at" bson:"created_at"`
	UpdatedAt time.Time          `json:"updated_at" bson:"updated_at"`
}

type NotificationDoc struct {
	ID          primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID     string             `json:"user_uid" bson:"user_uid"`
	Type        string             `json:"type" bson:"type"` // friend_request | friend_accepted
	Title       string             `json:"title" bson:"title"`
	Message     string             `json:"message" bson:"message"`
	ReferenceID string             `json:"reference_id,omitempty" bson:"reference_id,omitempty"`
	FromUID     string             `json:"from_uid,omitempty" bson:"from_uid,omitempty"`
	FromName    string             `json:"from_name,omitempty" bson:"from_name,omitempty"`
	FromEmail   string             `json:"from_email,omitempty" bson:"from_email,omitempty"`
	Status      string             `json:"status" bson:"status"` // pending | accepted | declined | info
	Read        bool               `json:"read" bson:"read"`
	CreatedAt   time.Time          `json:"created_at" bson:"created_at"`
}

type FriendSearchResult struct {
	UID    string `json:"uid"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Avatar string `json:"avatar,omitempty"`
}

func (h *FriendHandler) ensureIndexes() {
	if h.storage == nil || h.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	_, _ = h.storage.Mongo.Collection("friends").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_uid", Value: 1}, {Key: "friend_uid", Value: 1}},
		Options: options.Index().
			SetUnique(true).
			SetName("idx_user_friend_unique"),
	})
}

var excludedFriendRoles = []string{"parent", "admin", "superadmin", "tutor"}

func isRestrictedFriendRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "parent", "admin", "superadmin", "tutor":
		return true
	default:
		return false
	}
}

func isRestrictedRoleQuery(q string) bool {
	lower := strings.ToLower(strings.TrimSpace(q))
	return lower == "admin" || lower == "superadmin" || lower == "tutor"
}

func (h *FriendHandler) resolveUID(c *gin.Context) (string, bool) {
	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	if strings.TrimSpace(uid) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Unauthorized",
		})
		return "", false
	}
	return uid, true
}

// SearchByEmail searches active users in MongoDB by email prefix/substring.
// GET /api/v1/friends/search?q=...
func (h *FriendHandler) SearchByEmail(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Database unavailable",
		})
		return
	}

	q := strings.ToLower(strings.TrimSpace(c.Query("q")))
	if len(q) < 2 || isRestrictedRoleQuery(q) {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"results": []FriendSearchResult{},
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	filter := bson.M{
		"status": "active",
		"role":   bson.M{"$nin": excludedFriendRoles},
		"email":  primitive.Regex{Pattern: regexp.QuoteMeta(q), Options: "i"},
	}
	if oid, err := primitive.ObjectIDFromHex(uid); err == nil {
		filter["_id"] = bson.M{"$ne": oid}
	}

	cursor, err := h.storage.Mongo.Collection("users").Find(
		ctx,
		filter,
		options.Find().SetLimit(8),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to search users",
		})
		return
	}
	defer cursor.Close(ctx)

	results := make([]FriendSearchResult, 0)
	for cursor.Next(ctx) {
		var u models.User
		if err := cursor.Decode(&u); err != nil {
			continue
		}
		if isRestrictedFriendRole(u.Role) {
			continue
		}
		targetUID := u.ID.Hex()
		if targetUID == uid {
			continue
		}
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = strings.Split(u.Email, "@")[0]
		}
		results = append(results, FriendSearchResult{
			UID:   targetUID,
			Name:  name,
			Email: u.Email,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"results": results,
	})
}

// GetFriends returns the authenticated user's saved friend list.
// GET /api/v1/friends
func (h *FriendHandler) GetFriends(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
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

	cursor, err := h.storage.Mongo.Collection("friends").Find(
		ctx,
		bson.M{"user_uid": uid},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to fetch friends",
		})
		return
	}
	defer cursor.Close(ctx)

	friends := make([]FriendDoc, 0)
	_ = cursor.All(ctx, &friends)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"friends": friends,
	})
}

type addFriendReq struct {
	FriendEmail string `json:"friend_email"`
	FriendUID   string `json:"friend_uid"`
	Category    string `json:"category"`
}

// AddFriend verifies the friend email exists in MongoDB and stores the friendship.
// POST /api/v1/friends
func (h *FriendHandler) AddFriend(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Database unavailable",
		})
		return
	}

	var req addFriendReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid request payload",
		})
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.FriendEmail))
	targetUID := strings.TrimSpace(req.FriendUID)
	if email == "" && targetUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "friend_email or friend_uid is required",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	userFilter := bson.M{"status": "active", "role": bson.M{"$nin": excludedFriendRoles}}
	if email != "" {
		userFilter["email"] = email
	} else if oid, err := primitive.ObjectIDFromHex(targetUID); err == nil {
		userFilter["_id"] = oid
	} else {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "No user found",
		})
		return
	}

	var target models.User
	if err := h.storage.Mongo.Collection("users").FindOne(ctx, userFilter).Decode(&target); err != nil || isRestrictedFriendRole(target.Role) {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "No user found",
		})
		return
	}

	friendUID := target.ID.Hex()
	if friendUID == uid {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "You cannot add yourself as a friend",
		})
		return
	}

	name := strings.TrimSpace(target.Name)
	if name == "" {
		name = strings.Split(target.Email, "@")[0]
	}

	category := strings.TrimSpace(req.Category)
	if category == "" {
		category = "Study Buddy"
	}

	// Check if already friends
	var existingFriend FriendDoc
	if err := h.storage.Mongo.Collection("friends").FindOne(ctx, bson.M{
		"user_uid":   uid,
		"friend_uid": friendUID,
	}).Decode(&existingFriend); err == nil {
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"message": "Already in your friend list",
		})
		return
	}

	// Check if a pending friend request already exists
	var existingReq FriendRequestDoc
	if err := h.storage.Mongo.Collection("friend_requests").FindOne(ctx, bson.M{
		"from_uid": uid,
		"to_uid":   friendUID,
		"status":   "pending",
	}).Decode(&existingReq); err == nil {
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"message": "Friend request already sent",
		})
		return
	}

	// Resolve sender details
	fromNameVal, _ := c.Get("userName")
	fromEmailVal, _ := c.Get("userEmail")
	fromName, _ := fromNameVal.(string)
	fromEmail, _ := fromEmailVal.(string)
	if strings.TrimSpace(fromName) == "" {
		if fromEmail != "" {
			fromName = strings.Split(fromEmail, "@")[0]
		} else {
			fromName = "Learner"
		}
	}

	now := time.Now().UTC()
	reqDoc := FriendRequestDoc{
		ID:        primitive.NewObjectID(),
		FromUID:   uid,
		FromName:  fromName,
		FromEmail: fromEmail,
		ToUID:     friendUID,
		ToName:    name,
		ToEmail:   target.Email,
		Category:  category,
		Status:    "pending",
		CreatedAt: now,
		UpdatedAt: now,
	}

	if _, err := h.storage.Mongo.Collection("friend_requests").InsertOne(ctx, reqDoc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to send friend request",
		})
		return
	}

	// Create notification for the recipient user
	notifDoc := NotificationDoc{
		ID:          primitive.NewObjectID(),
		UserUID:     friendUID,
		Type:        "friend_request",
		Title:       "Friend Request",
		Message:     fromName + " (" + fromEmail + ") sent you a friend request",
		ReferenceID: reqDoc.ID.Hex(),
		FromUID:     uid,
		FromName:    fromName,
		FromEmail:   fromEmail,
		Status:      "pending",
		Read:        false,
		CreatedAt:   now,
	}
	_, _ = h.storage.Mongo.Collection("notifications").InsertOne(ctx, notifDoc)

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"status":  "pending",
		"message": "Friend request sent to " + target.Email,
		"request": reqDoc,
	})
}

// RemoveFriend removes a saved friend from the authenticated user's list.
// DELETE /api/v1/friends/:id
func (h *FriendHandler) RemoveFriend(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"message": "Database unavailable",
		})
		return
	}

	oid, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid friend ID",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := h.storage.Mongo.Collection("friends").DeleteOne(ctx, bson.M{"_id": oid, "user_uid": uid})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to remove friend",
		})
		return
	}
	if res.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "Friend not found",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
	})
}

// GetNotifications returns notifications for the authenticated user.
// GET /api/v1/notifications
func (h *FriendHandler) GetNotifications(c *gin.Context) {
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

	cursor, err := h.storage.Mongo.Collection("notifications").Find(
		ctx,
		bson.M{"user_uid": uid},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(30),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to fetch notifications"})
		return
	}
	defer cursor.Close(ctx)

	list := make([]NotificationDoc, 0)
	_ = cursor.All(ctx, &list)

	unreadCount := 0
	for _, n := range list {
		if !n.Read {
			unreadCount++
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":       true,
		"notifications": list,
		"unreadCount":   unreadCount,
	})
}

// MarkAllNotificationsRead marks all notifications as read for the authenticated user.
// POST /api/v1/notifications/read-all
func (h *FriendHandler) MarkAllNotificationsRead(c *gin.Context) {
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

	_, _ = h.storage.Mongo.Collection("notifications").UpdateMany(
		ctx,
		bson.M{"user_uid": uid, "read": false},
		bson.M{"$set": bson.M{"read": true}},
	)

	c.JSON(http.StatusOK, gin.H{"success": true})
}

type respondFriendRequestPayload struct {
	Action string `json:"action" binding:"required"` // accept | decline
}

// RespondToFriendRequest lets the recipient accept or decline a pending friend request.
// POST /api/v1/friends/requests/:id/respond
func (h *FriendHandler) RespondToFriendRequest(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	reqOID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request ID"})
		return
	}

	var payload respondFriendRequestPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "action (accept/decline) is required"})
		return
	}

	action := strings.ToLower(strings.TrimSpace(payload.Action))
	if action != "accept" && action != "decline" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "action must be accept or decline"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	reqColl := h.storage.Mongo.Collection("friend_requests")
	var friendReq FriendRequestDoc
	if err := reqColl.FindOne(ctx, bson.M{
		"_id":    reqOID,
		"to_uid": uid,
		"status": "pending",
	}).Decode(&friendReq); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Pending friend request not found"})
		return
	}

	now := time.Now().UTC()
	newStatus := "declined"
	if action == "accept" {
		newStatus = "accepted"
	}

	_, _ = reqColl.UpdateOne(
		ctx,
		bson.M{"_id": reqOID},
		bson.M{"$set": bson.M{"status": newStatus, "updated_at": now}},
	)
	_, _ = h.storage.Mongo.Collection("notifications").UpdateMany(
		ctx,
		bson.M{"user_uid": uid, "reference_id": reqOID.Hex()},
		bson.M{"$set": bson.M{"status": newStatus, "read": true}},
	)

	if action == "accept" {
		friendsColl := h.storage.Mongo.Collection("friends")
		cat := friendReq.Category
		if cat == "" {
			cat = "Study Buddy"
		}

		// Create bidirectional friend entries (sender -> recipient, recipient -> sender)
		_, _ = friendsColl.UpdateOne(
			ctx,
			bson.M{"user_uid": friendReq.FromUID, "friend_uid": friendReq.ToUID},
			bson.M{"$setOnInsert": FriendDoc{
				ID:          primitive.NewObjectID(),
				UserUID:     friendReq.FromUID,
				FriendUID:   friendReq.ToUID,
				FriendName:  friendReq.ToName,
				FriendEmail: friendReq.ToEmail,
				Category:    cat,
				CreatedAt:   now,
			}},
			options.Update().SetUpsert(true),
		)
		_, _ = friendsColl.UpdateOne(
			ctx,
			bson.M{"user_uid": friendReq.ToUID, "friend_uid": friendReq.FromUID},
			bson.M{"$setOnInsert": FriendDoc{
				ID:          primitive.NewObjectID(),
				UserUID:     friendReq.ToUID,
				FriendUID:   friendReq.FromUID,
				FriendName:  friendReq.FromName,
				FriendEmail: friendReq.FromEmail,
				Category:    cat,
				CreatedAt:   now,
			}},
			options.Update().SetUpsert(true),
		)

		// Notify the original sender that their request was accepted
		_, _ = h.storage.Mongo.Collection("notifications").InsertOne(ctx, NotificationDoc{
			ID:        primitive.NewObjectID(),
			UserUID:   friendReq.FromUID,
			Type:      "friend_accepted",
			Title:     "Friend Request Accepted",
			Message:   friendReq.ToName + " (" + friendReq.ToEmail + ") accepted your friend request",
			FromUID:   friendReq.ToUID,
			FromName:  friendReq.ToName,
			FromEmail: friendReq.ToEmail,
			Status:    "info",
			Read:      false,
			CreatedAt: now,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"status":  newStatus,
	})
}

type updateFriendCategoryReq struct {
	Category string `json:"category" binding:"required"`
}

// UpdateFriendCategory updates the category label of a saved friend.
// PATCH /api/v1/friends/:id/category
func (h *FriendHandler) UpdateFriendCategory(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	oid, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid friend ID"})
		return
	}

	var req updateFriendCategoryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Category is required"})
		return
	}

	cat := strings.TrimSpace(req.Category)
	if cat == "" {
		cat = "Study Buddy"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var updated FriendDoc
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	err = h.storage.Mongo.Collection("friends").FindOneAndUpdate(
		ctx,
		bson.M{"_id": oid, "user_uid": uid},
		bson.M{"$set": bson.M{"category": cat}},
		opts,
	).Decode(&updated)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Friend not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"friend":  updated,
	})
}

// GetGroups returns all friend groups created by the authenticated user.
// GET /api/v1/friends/groups
func (h *FriendHandler) GetGroups(c *gin.Context) {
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

	cursor, err := h.storage.Mongo.Collection("friend_groups").Find(
		ctx,
		bson.M{"user_uid": uid},
		options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to fetch friend groups"})
		return
	}
	defer cursor.Close(ctx)

	groups := make([]FriendGroupDoc, 0)
	_ = cursor.All(ctx, &groups)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"groups":  groups,
	})
}

type createGroupReq struct {
	Name       string   `json:"name" binding:"required"`
	Category   string   `json:"category"`
	MemberUIDs []string `json:"member_uids"`
}

// CreateGroup creates a new friend group from the user's saved friends.
// POST /api/v1/friends/groups
func (h *FriendHandler) CreateGroup(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req createGroupReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Group name is required"})
		return
	}

	groupName := strings.TrimSpace(req.Name)
	if groupName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Group name cannot be empty"})
		return
	}
	category := strings.TrimSpace(req.Category)
	if category == "" {
		category = "Study Group"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// Resolve members strictly from the user's saved friends
	members := make([]FriendGroupMember, 0)
	validUIDs := make([]string, 0)
	if len(req.MemberUIDs) > 0 {
		cur, err := h.storage.Mongo.Collection("friends").Find(ctx, bson.M{
			"user_uid":   uid,
			"friend_uid": bson.M{"$in": req.MemberUIDs},
		})
		if err == nil {
			defer cur.Close(ctx)
			for cur.Next(ctx) {
				var f FriendDoc
				if err := cur.Decode(&f); err == nil {
					validUIDs = append(validUIDs, f.FriendUID)
					members = append(members, FriendGroupMember{
						UID:   f.FriendUID,
						Name:  f.FriendName,
						Email: f.FriendEmail,
					})
				}
			}
		}
	}

	now := time.Now().UTC()
	doc := FriendGroupDoc{
		ID:         primitive.NewObjectID(),
		UserUID:    uid,
		Name:       groupName,
		Category:   category,
		MemberUIDs: validUIDs,
		Members:    members,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	if _, err := h.storage.Mongo.Collection("friend_groups").InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to create friend group"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"group":   doc,
	})
}

// DeleteGroup removes a friend group owned by the authenticated user.
// DELETE /api/v1/friends/groups/:id
func (h *FriendHandler) DeleteGroup(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	oid, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid group ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := h.storage.Mongo.Collection("friend_groups").DeleteOne(ctx, bson.M{"_id": oid, "user_uid": uid})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to delete group"})
		return
	}
	if res.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Group not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
	})
}

// GetNotifications returns notifications for the authenticated user.
// GET /api/v1/notifications
