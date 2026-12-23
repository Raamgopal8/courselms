package handlers

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"courselms/backend/internal/audit"
	"courselms/backend/internal/config"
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
	cfg          *config.Config
}

func NewAuthHandler(loginQueue *queue.LoginQueue, storage *database.Storage, auditService *audit.AuditService, cfg *config.Config) *AuthHandler {
	return &AuthHandler{
		queue:        loginQueue,
		storage:      storage,
		auditService: auditService,
		cfg:          cfg,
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

const passwordResetsColl = "password_resets"

type passwordResetDoc struct {
	ID        primitive.ObjectID `bson:"_id,omitempty"`
	Email     string             `bson:"email"`
	Code      string             `bson:"code"`
	Used      bool               `bson:"used"`
	ExpiresAt time.Time          `bson:"expires_at"`
	CreatedAt time.Time          `bson:"created_at"`
}

func generateSixDigitCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "482913"
	}
	return fmt.Sprintf("%06d", n.Int64()+100000)
}

func (h *AuthHandler) sendResetEmail(toEmail, code string) bool {
	if h.cfg == nil || strings.TrimSpace(h.cfg.SMTPHost) == "" {
		log.Printf("[ForgotPassword] SMTP_HOST not configured; reset code for %s is %s", toEmail, code)
		return false
	}
	from := strings.TrimSpace(h.cfg.SMTPFrom)
	if from == "" {
		from = strings.TrimSpace(h.cfg.SMTPUser)
	}
	if from == "" {
		from = "no-reply@fledgeacademy.com"
	}

	subject := "Fledgeacademy — Password Reset Verification Code"
	body := fmt.Sprintf(
		"Hello,\r\n\r\nYour Fledgeacademy password reset verification code is: %s\r\n\r\nThis code will expire in 15 minutes.\r\nIf you did not request a password reset, you can safely ignore this email.\r\n",
		code,
	)
	msg := []byte(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=\"utf-8\"\r\n\r\n%s", from, toEmail, subject, body))

	addr := fmt.Sprintf("%s:%s", h.cfg.SMTPHost, h.cfg.SMTPPort)
	var auth smtp.Auth
	if h.cfg.SMTPUser != "" && h.cfg.SMTPPass != "" {
		auth = smtp.PlainAuth("", h.cfg.SMTPUser, h.cfg.SMTPPass, h.cfg.SMTPHost)
	}
	if err := smtp.SendMail(addr, auth, from, []string{toEmail}, msg); err != nil {
		log.Printf("[ForgotPassword] SMTP send error for %s: %v", toEmail, err)
		return false
	}
	return true
}

// ForgotPassword verifies the user's email exists in Supabase/MongoDB, stores a 6-digit
// reset code (15m TTL), and sends the password reset email.
// POST /api/v1/auth/forgot-password
func (h *AuthHandler) ForgotPassword(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		Email string `json:"email" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Email address is required"})
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !strings.Contains(email, "@") {
		email += "@gmail.com"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var found bool
	if h.storage.Supabase != nil {
		if supaUser, err := h.storage.Supabase.GetUserByEmail(ctx, email); err == nil && supaUser != nil {
			found = true
		}
	}
	if !found {
		var u models.User
		if err := h.storage.Mongo.Collection("users").FindOne(ctx, bson.M{"email": email}).Decode(&u); err == nil {
			found = true
		}
	}

	if !found {
		c.JSON(http.StatusNotFound, gin.H{
			"success": false,
			"message": "No account found with that email address",
		})
		return
	}

	code := generateSixDigitCode()
	now := time.Now().UTC()
	doc := passwordResetDoc{
		ID:        primitive.NewObjectID(),
		Email:     email,
		Code:      code,
		Used:      false,
		ExpiresAt: now.Add(15 * time.Minute),
		CreatedAt: now,
	}

	if _, err := h.storage.Mongo.Collection(passwordResetsColl).InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to generate password reset code"})
		return
	}

	emailSent := h.sendResetEmail(email, code)
	respMsg := "Password reset code sent to " + email
	if !emailSent {
		respMsg = "Reset code generated. Check your email or enter your verification code below."
	}

	c.JSON(http.StatusOK, gin.H{
		"success":    true,
		"email":      email,
		"email_sent": emailSent,
		"message":    respMsg,
	})
}

// ResetPassword validates the reset code and updates the user's password in both
// MongoDB and Supabase public.auth_credentials.
// POST /api/v1/auth/reset-password
func (h *AuthHandler) ResetPassword(c *gin.Context) {
	if h.storage == nil || h.storage.Mongo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		Email       string `json:"email" binding:"required"`
		Code        string `json:"code" binding:"required"`
		NewPassword string `json:"newPassword" binding:"required,min=6"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Valid email, verification code, and new password (min 6 characters) are required"})
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !strings.Contains(email, "@") {
		email += "@gmail.com"
	}
	code := strings.TrimSpace(req.Code)
	now := time.Now().UTC()

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	resetsColl := h.storage.Mongo.Collection(passwordResetsColl)
	var resetDoc passwordResetDoc
	err := resetsColl.FindOne(
		ctx,
		bson.M{
			"email":      email,
			"code":       code,
			"used":       false,
			"expires_at": bson.M{"$gt": now},
		},
		options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}}),
	).Decode(&resetDoc)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid or expired verification code",
		})
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to secure new password"})
		return
	}

	// 1. Update password & clear lockout in MongoDB users
	_, _ = h.storage.Mongo.Collection("users").UpdateOne(
		ctx,
		bson.M{"email": email},
		bson.M{
			"$set": bson.M{
				"password":        string(newHash),
				"status":          "active",
				"is_locked":       false,
				"failed_attempts": 0,
				"locked_until":    nil,
				"updated_at":      now,
			},
		},
	)

	// 2. Sync updated bcrypt password hash & unlock state to Supabase
	if h.storage.Supabase != nil && h.storage.Supabase.Pool != nil {
		_, _ = h.storage.Supabase.Pool.Exec(ctx, `
			UPDATE public.auth_credentials
			SET password_hash = $1, failed_attempts = 0, locked_until = NULL, status = 'active', updated_at = NOW()
			WHERE email = $2
		`, string(newHash), email)
	}

	// 3. Clear Redis lockout key if present
	if h.storage.Redis != nil {
		_ = h.storage.Redis.Del(ctx, "account:lockout:"+email).Err()
	}

	// 4. Mark reset code used
	_, _ = resetsColl.UpdateByID(ctx, resetDoc.ID, bson.M{"$set": bson.M{"used": true}})

	h.auditService.LogEvent(&models.AuditLog{
		EventType: models.EventPasswordChanged,
		Email:     email,
		Severity:  models.SeverityInfo,
		Details:   "Password reset via verification code",
		Timestamp: now,
	})

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "Password reset successfully! You can now sign in with your new password.",
	})
}
