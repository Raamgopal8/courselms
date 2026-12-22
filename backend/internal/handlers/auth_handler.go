package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"courselms/backend/internal/audit"
	"courselms/backend/internal/database"
	"courselms/backend/internal/models"
	"courselms/backend/internal/queue"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

type AuthHandler struct {
	queue        *queue.LoginQueue
	storage      *database.Storage
	auditService *audit.AuditService
}

func NewAuthHandler(loginQueue *queue.LoginQueue, storage *database.Storage, auditService *audit.AuditService) *AuthHandler {
	return &AuthHandler{
		queue:        loginQueue,
		storage:      storage,
		auditService: auditService,
	}
}

func (h *AuthHandler) Login(c *gin.Context) {
	var req models.LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid request payload. Valid email and password required.",
		})
		return
	}

	clientIP, _ := c.Get("RealClientIP")
	clientIPStr, _ := clientIP.(string)
	if clientIPStr == "" {
		clientIPStr = c.ClientIP()
	}

	cfRay, _ := c.Get("CFRay")
	cfRayStr, _ := cfRay.(string)

	cfCountry, _ := c.Get("CFCountry")
	cfCountryStr, _ := cfCountry.(string)

	userAgent := c.Request.UserAgent()

	// Dispatch through concurrent Login Queue System with full security metadata
	resp, status, _ := h.queue.Enqueue(c.Request.Context(), &req, clientIPStr, userAgent, cfRayStr, cfCountryStr)

	// Set queue monitoring headers on response
	stats := h.queue.GetStats()
	c.Header("X-Queue-Depth", fmt.Sprintf("%d", stats.QueueDepth))
	c.Header("X-Queue-Workers", fmt.Sprintf("%d", stats.ActiveWorkers))

	c.JSON(status, resp)
}

func (h *AuthHandler) GetQueueStatus(c *gin.Context) {
	stats := h.queue.GetStats()
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"queue":   stats,
	})
}

func (h *AuthHandler) GetMe(c *gin.Context) {
	userId, _ := c.Get("userId")
	email, _ := c.Get("userEmail")
	role, _ := c.Get("userRole")
	name, _ := c.Get("userName")

	if h.storage != nil && h.storage.Mongo != nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		emailStr, _ := email.(string)
		uidStr, _ := userId.(string)
		filter := bson.M{"email": strings.ToLower(strings.TrimSpace(emailStr))}
		if oid, err := primitive.ObjectIDFromHex(strings.TrimSpace(uidStr)); err == nil {
			filter = bson.M{"$or": []bson.M{{"_id": oid}, {"email": strings.ToLower(strings.TrimSpace(emailStr))}}}
		}
		var user models.User
		if err := h.storage.Mongo.Collection("users").FindOne(ctx, filter).Decode(&user); err == nil {
			if user.IsLocked || (user.LockedUntil != nil && user.LockedUntil.After(time.Now())) {
				c.JSON(http.StatusLocked, gin.H{
					"success":   false,
					"is_locked": true,
					"message":   "Account is locked",
				})
				return
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"user": gin.H{
			"id":    userId,
			"email": email,
			"role":  role,
			"name":  name,
		},
	})
}

// ChangePassword allows an authenticated user to update their credentials
func (h *AuthHandler) ChangePassword(c *gin.Context) {
	emailVal, exists := c.Get("userEmail")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Unauthorized context",
		})
		return
	}
	email := emailVal.(string)

	var req models.PasswordChangeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid password payload. Password must be at least 6 characters.",
		})
		return
	}

	clientIP, _ := c.Get("RealClientIP")
	clientIPStr, _ := clientIP.(string)
	if clientIPStr == "" {
		clientIPStr = c.ClientIP()
	}
	userAgent := c.Request.UserAgent()

	usersColl := h.storage.Mongo.Collection("users")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	uidVal, _ := c.Get("uid")
	uidStr, _ := uidVal.(string)
	normalizedEmail := strings.ToLower(strings.TrimSpace(email))
	userFilter := bson.M{"email": normalizedEmail}
	if oid, oidErr := primitive.ObjectIDFromHex(strings.TrimSpace(uidStr)); oidErr == nil {
		userFilter = bson.M{"$or": []bson.M{{"_id": oid}, {"email": normalizedEmail}}}
	}

	var user models.User
	mongoErr := usersColl.FindOne(ctx, userFilter).Decode(&user)

	var supaUser *models.User
	if h.storage.Supabase != nil {
		if sUser, sErr := h.storage.Supabase.GetUserByEmail(ctx, normalizedEmail); sErr == nil && sUser != nil {
			supaUser = sUser
		}
	}

	if mongoErr != nil && supaUser == nil {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "User not found",
		})
		return
	}

	verifyPassword := func(stored, candidate string) bool {
		if stored == "" {
			return false
		}
		if bcrypt.CompareHashAndPassword([]byte(stored), []byte(candidate)) == nil {
			return true
		}
		return stored == candidate
	}

	// Verify current password against MongoDB or Supabase (supports bcrypt & legacy plaintext)
	passwordMatched := (mongoErr == nil && verifyPassword(user.Password, req.CurrentPassword)) ||
		(supaUser != nil && verifyPassword(supaUser.Password, req.CurrentPassword))

	if !passwordMatched {
		auditUserID := user.ID.Hex()
		auditEmail := user.Email
		if auditEmail == "" && supaUser != nil {
			auditEmail = supaUser.Email
			auditUserID = supaUser.UID
		}
		h.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventSuspiciousActivity,
			UserID:    auditUserID,
			Email:     auditEmail,
			IPAddress: clientIPStr,
			UserAgent: userAgent,
			Severity:  models.SeverityWarn,
			Details:   "Failed password change attempt: incorrect current password provided",
			Timestamp: time.Now().UTC(),
		})

		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Current password does not match",
		})
		return
	}

	// Hash new password
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to secure new password",
		})
		return
	}

	now := time.Now().UTC()
	if mongoErr == nil {
		_, err = usersColl.UpdateByID(ctx, user.ID, bson.M{
			"$set": bson.M{
				"password":   string(newHash),
				"updated_at": now,
			},
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"success": false,
				"message": "Failed to update password in database",
			})
			return
		}
	}

	targetEmail := user.Email
	if targetEmail == "" && supaUser != nil {
		targetEmail = supaUser.Email
	}

	// Sync updated bcrypt password hash to Supabase Shared Pooler
	if h.storage.Supabase != nil && h.storage.Supabase.Pool != nil {
		_, _ = h.storage.Supabase.Pool.Exec(ctx, `
			UPDATE public.auth_credentials
			SET password_hash = $1, updated_at = NOW()
			WHERE email = $2
		`, string(newHash), targetEmail)
	}

	// Audit log password change
	h.auditService.LogEvent(&models.AuditLog{
		EventType: models.EventPasswordChanged,
		UserID:    user.ID.Hex(),
		Email:     user.Email,
		IPAddress: clientIPStr,
		UserAgent: userAgent,
		Severity:  models.SeverityInfo,
		Details:   "User password changed successfully",
		Timestamp: now,
	})

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Password changed successfully",
	})
}

// ToggleMFA enables or disables MFA for the authenticated user
func (h *AuthHandler) ToggleMFA(c *gin.Context) {
	emailVal, exists := c.Get("userEmail")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Unauthorized context",
		})
		return
	}
	email := emailVal.(string)

	var req models.MFAToggleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid MFA request payload",
		})
		return
	}

	clientIP, _ := c.Get("RealClientIP")
	clientIPStr, _ := clientIP.(string)
	if clientIPStr == "" {
		clientIPStr = c.ClientIP()
	}
	userAgent := c.Request.UserAgent()

	usersColl := h.storage.Mongo.Collection("users")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	// ToggleMFA lookup by uid or normalized email
	uidVal, _ := c.Get("uid")
	uidStr, _ := uidVal.(string)
	normalizedEmail := strings.ToLower(strings.TrimSpace(email))
	userFilter := bson.M{"email": normalizedEmail}
	if oid, oidErr := primitive.ObjectIDFromHex(strings.TrimSpace(uidStr)); oidErr == nil {
		userFilter = bson.M{"$or": []bson.M{{"_id": oid}, {"email": normalizedEmail}}}
	}

	var user models.User
	err := usersColl.FindOne(ctx, userFilter).Decode(&user)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "User not found",
		})
		return
	}

	now := time.Now().UTC()
	_, err = usersColl.UpdateByID(ctx, user.ID, bson.M{
		"$set": bson.M{
			"mfa_enabled": req.Enable,
			"updated_at":  now,
		},
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to update MFA settings in database",
		})
		return
	}

	eventType := models.EventMFAEnabled
	details := "Two-factor authentication enabled for account"
	if !req.Enable {
		eventType = models.EventMFADisabled
		details = "Two-factor authentication disabled for account"
	}

	h.auditService.LogEvent(&models.AuditLog{
		EventType: eventType,
		UserID:    user.ID.Hex(),
		Email:     user.Email,
		IPAddress: clientIPStr,
		UserAgent: userAgent,
		Severity:  models.SeverityInfo,
		Details:   details,
		Timestamp: now,
	})

	c.JSON(http.StatusOK, gin.H{
		"success":    true,
		"mfaEnabled": req.Enable,
		"message":    details,
	})
}

// GetUserLockStatuses returns all users with their boolean is_locked status for the admin panel.
// GET /api/v1/admin/users/lock-status
func (h *AuthHandler) GetUserLockStatuses(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(200)
	cur, err := h.storage.Mongo.Collection("users").Find(ctx, bson.M{}, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to fetch user lock statuses"})
		return
	}
	defer cur.Close(ctx)

	users := make([]gin.H, 0)
	for cur.Next(ctx) {
		var u models.User
		if cur.Decode(&u) == nil {
			users = append(users, gin.H{
				"id":              u.ID.Hex(),
				"uid":             u.UID,
				"name":            u.Name,
				"email":           u.Email,
				"role":            u.Role,
				"is_locked":       u.IsLocked,
				"status":          u.Status,
				"failed_attempts": u.FailedAttempts,
				"locked_until":    u.LockedUntil,
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "users": users})
}

// ToggleUserAccountLock enables or disables account lock (is_locked boolean) from fledgemaster admin.
// POST /api/v1/admin/users/lock or POST /api/v1/admin/users/:id/lock
func (h *AuthHandler) ToggleUserAccountLock(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	var req models.AccountLockToggleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid request payload"})
		return
	}

	var lock bool
	if req.IsLocked != nil {
		lock = *req.IsLocked
	} else {
		switch strings.ToLower(strings.TrimSpace(req.Status)) {
		case "lock", "locked", "true", "enable", "enabled", "1":
			lock = true
		case "unlock", "unlocked", "active", "false", "disable", "disabled", "0":
			lock = false
		default:
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Provide is_locked (boolean) or status (locked/active)"})
			return
		}
	}

	targetID := strings.TrimSpace(c.Param("id"))
	if targetID == "" {
		targetID = strings.TrimSpace(req.UserID)
	}
	targetEmail := strings.ToLower(strings.TrimSpace(req.Email))

	if targetID == "" && targetEmail == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "user_id or email is required"})
		return
	}

	filter := bson.M{"email": targetEmail}
	if targetID != "" {
		if oid, err := primitive.ObjectIDFromHex(targetID); err == nil {
			filter = bson.M{"_id": oid}
		} else {
			filter = bson.M{"uid": targetID}
		}
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	usersColl := h.storage.Mongo.Collection("users")
	var user models.User
	if err := usersColl.FindOne(ctx, filter).Decode(&user); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "User not found"})
		return
	}

	now := time.Now().UTC()
	updateFields := bson.M{
		"is_locked":  lock,
		"updated_at": now,
	}
	if lock {
		updateFields["status"] = "locked"
		updateFields["locked_until"] = nil
	} else {
		updateFields["status"] = "active"
		updateFields["failed_attempts"] = 0
		updateFields["locked_until"] = nil
	}

	if _, err := usersColl.UpdateByID(ctx, user.ID, bson.M{"$set": updateFields}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update account lock status"})
		return
	}

	if h.storage.Redis != nil {
		if lock {
			_ = h.storage.Redis.Set(ctx, "account:lockout:"+user.Email, "admin_locked", 0).Err()
		} else {
			_ = h.storage.Redis.Del(ctx, "account:lockout:"+user.Email).Err()
		}
	}

	if !lock && h.storage.Supabase != nil && h.storage.Supabase.Pool != nil {
		_ = h.storage.Supabase.ResetUserFailedAttempts(ctx, user.Email)
	}

	eventType := models.EventAccountUnlocked
	details := "Account unlocked by administrator"
	if lock {
		eventType = models.EventAccountLocked
		details = "Account locked by administrator"
	}
	h.auditService.LogEvent(&models.AuditLog{
		EventType: eventType,
		UserID:    user.ID.Hex(),
		Email:     user.Email,
		Severity:  models.SeverityWarn,
		Details:   details,
		Timestamp: now,
	})

	c.JSON(http.StatusOK, gin.H{
		"success":   true,
		"user_id":   user.ID.Hex(),
		"email":     user.Email,
		"is_locked": lock,
		"status":    updateFields["status"],
	})
}
