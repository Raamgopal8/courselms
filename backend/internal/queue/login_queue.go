package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"courselms/backend/internal/audit"
	"courselms/backend/internal/database"
	"courselms/backend/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrQueueFull    = errors.New("login queue capacity exceeded; server is handling high concurrency")
	ErrQueueTimeout = errors.New("login request timed out in queue")
)

type LoginJob struct {
	Ctx        context.Context
	Request    *models.LoginRequest
	ResultChan chan *models.LoginResult
	EnqueuedAt time.Time
	ClientIP   string
	UserAgent  string
	CFRay      string
	CFCountry  string
}

type LoginQueue struct {
	storage            *database.Storage
	auditService       *audit.AuditService
	jobs               chan *LoginJob
	workers            int
	capacity           int
	jwtSecret          []byte
	timeout            time.Duration
	maxFailedAttempts  int
	lockoutDuration    time.Duration
	pendingJobs        int64
	activeWorkers      int64
	processedCount     int64
	droppedCount       int64
	totalWaitTimeMs    int64
}

func NewLoginQueue(
	storage *database.Storage,
	auditService *audit.AuditService,
	workers, capacity int,
	jwtSecret string,
	timeoutSec int,
	maxFailedAttempts int,
	lockoutMinutes int,
) *LoginQueue {
	if maxFailedAttempts <= 0 {
		maxFailedAttempts = 5
	}
	if lockoutMinutes <= 0 {
		lockoutMinutes = 15
	}

	q := &LoginQueue{
		storage:            storage,
		auditService:       auditService,
		jobs:               make(chan *LoginJob, capacity),
		workers:            workers,
		capacity:           capacity,
		jwtSecret:          []byte(jwtSecret),
		timeout:            time.Duration(timeoutSec) * time.Second,
		maxFailedAttempts:  maxFailedAttempts,
		lockoutDuration:    time.Duration(lockoutMinutes) * time.Minute,
	}

	q.startWorkers()
	return q
}

func (q *LoginQueue) startWorkers() {
	log.Printf("[LoginQueue] Initializing %d concurrent authentication workers (Queue capacity: %d, Max failed attempts: %d, Lockout duration: %v)...",
		q.workers, q.capacity, q.maxFailedAttempts, q.lockoutDuration)
	for i := 1; i <= q.workers; i++ {
		go q.workerLoop(i)
	}
}

func (q *LoginQueue) workerLoop(workerID int) {
	for job := range q.jobs {
		atomic.AddInt64(&q.pendingJobs, -1)
		atomic.AddInt64(&q.activeWorkers, 1)

		waitDuration := time.Since(job.EnqueuedAt)
		atomic.AddInt64(&q.totalWaitTimeMs, waitDuration.Milliseconds())

		select {
		case <-job.Ctx.Done():
			job.ResultChan <- &models.LoginResult{
				Response: &models.LoginResponse{
					Success: false,
					Message: "Client cancelled or request timed out before authentication",
				},
				Error:  job.Ctx.Err(),
				Status: http.StatusRequestTimeout,
			}
		default:
			result := q.processLogin(job)
			job.ResultChan <- result
		}

		atomic.AddInt64(&q.activeWorkers, -1)
		atomic.AddInt64(&q.processedCount, 1)
	}
}

func (q *LoginQueue) processLogin(job *LoginJob) *models.LoginResult {
	req := job.Request
	now := time.Now().UTC()

	// 1. Scalability: Fast Redis O(1) Lockout Check before querying MongoDB
	if q.storage.Redis != nil {
		rCtx, rCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		lockoutTTL, err := q.storage.Redis.TTL(rCtx, "account:lockout:"+req.Email).Result()
		rCancel()

		if err == nil && lockoutTTL > 0 {
			remainingSec := int64(lockoutTTL.Seconds())
			q.auditService.LogEvent(&models.AuditLog{
				EventType: models.EventSuspiciousActivity,
				Email:     req.Email,
				IPAddress: job.ClientIP,
				UserAgent: job.UserAgent,
				CFRay:     job.CFRay,
				CFCountry: job.CFCountry,
				Severity:  models.SeverityAlert,
				Details:   fmt.Sprintf("Attempt to authenticate while account is locked (TTL remaining: %ds)", remainingSec),
				Metadata: map[string]interface{}{
					"lockoutRemainingSec": remainingSec,
					"source":              "redis_fast_check",
				},
				Timestamp: now,
			})

			return &models.LoginResult{
				Response: &models.LoginResponse{
					Success:            false,
					Message:            fmt.Sprintf("Account is temporarily locked due to multiple failed login attempts. Please try again in %d minutes and %d seconds.", remainingSec/60, remainingSec%60),
					LockoutRemainingMs: remainingSec * 1000,
					RemainingAttempts:  0,
				},
				Error:  errors.New("account locked"),
				Status: http.StatusLocked, // 423 Locked
			}
		}
	}

	// 2. Query User Credentials from Supabase Shared Pooler (or MongoDB Atlas fallback)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var user models.User
	var isSupabaseUser bool
	usersColl := q.storage.Mongo.Collection("users")

	// 2a. Supabase Shared Pooler
	if q.storage.Supabase != nil {
		supaUser, err := q.storage.Supabase.GetUserByEmail(ctx, req.Email)
		if err == nil && supaUser != nil {
			user = *supaUser
			isSupabaseUser = true
		}
	}

	// 2b. MongoDB Atlas Fallback
	if !isSupabaseUser {
		err := usersColl.FindOne(ctx, bson.M{"email": req.Email}).Decode(&user)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				// Record audit log for nonexistent user login attempt (potential enumeration)
				q.auditService.LogEvent(&models.AuditLog{
					EventType: models.EventLoginFailed,
					Email:     req.Email,
					IPAddress: job.ClientIP,
					UserAgent: job.UserAgent,
					CFRay:     job.CFRay,
					CFCountry: job.CFCountry,
					Severity:  models.SeverityWarn,
					Details:   "Login attempt with unassociated email address",
					Timestamp: now,
				})

				return &models.LoginResult{
					Response: &models.LoginResponse{
						Success: false,
						Message: "Invalid email or password",
					},
					Error:  errors.New("invalid credentials"),
					Status: http.StatusUnauthorized,
				}
			}

			return &models.LoginResult{
				Response: &models.LoginResponse{
					Success: false,
					Message: "Database error during authentication",
				},
				Error:  err,
				Status: http.StatusInternalServerError,
			}
		}
	}

	// 3. Check MongoDB Account Lockout State (Admin boolean lock or active timed lockout)
	if user.IsLocked && user.LockedUntil == nil {
		q.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventSuspiciousActivity,
			UserID:    user.ID.Hex(),
			Email:     user.Email,
			IPAddress: job.ClientIP,
			UserAgent: job.UserAgent,
			CFRay:     job.CFRay,
			CFCountry: job.CFCountry,
			Severity:  models.SeverityAlert,
			Details:   "Login rejected: account is locked by administrator",
			Timestamp: now,
		})

		return &models.LoginResult{
			Response: &models.LoginResponse{
				Success:           false,
				Message:           "Your account has been locked by an administrator. Please contact support.",
				RemainingAttempts: 0,
			},
			Error:  errors.New("account locked"),
			Status: http.StatusLocked,
		}
	}

	if user.LockedUntil != nil && user.LockedUntil.After(now) {
		remainingDuration := user.LockedUntil.Sub(now)
		remainingSec := int64(remainingDuration.Seconds())

		// Ensure Redis has the lockout key populated
		if q.storage.Redis != nil {
			go func() {
				rCtx, rCancel := context.WithTimeout(context.Background(), 1*time.Second)
				defer rCancel()
				_ = q.storage.Redis.Set(rCtx, "account:lockout:"+user.Email, "locked", remainingDuration).Err()
			}()
		}

		q.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventSuspiciousActivity,
			UserID:    user.ID.Hex(),
			Email:     user.Email,
			IPAddress: job.ClientIP,
			UserAgent: job.UserAgent,
			CFRay:     job.CFRay,
			CFCountry: job.CFCountry,
			Severity:  models.SeverityAlert,
			Details:   fmt.Sprintf("Login rejected: account is actively locked until %s", user.LockedUntil.Format(time.RFC3339)),
			Metadata: map[string]interface{}{
				"lockedUntil":        user.LockedUntil.Format(time.RFC3339),
				"lockoutRemainingMs": remainingDuration.Milliseconds(),
			},
			Timestamp: now,
		})

		return &models.LoginResult{
			Response: &models.LoginResponse{
				Success:            false,
				Message:            fmt.Sprintf("Account is temporarily locked due to multiple failed login attempts. Please try again in %d minutes and %d seconds.", remainingSec/60, remainingSec%60),
				LockedUntil:        user.LockedUntil,
				LockoutRemainingMs: remainingDuration.Milliseconds(),
				RemainingAttempts:  0,
			},
			Error:  errors.New("account locked"),
			Status: http.StatusLocked,
		}
	}

	// If lockout expired, auto-unlock
	if user.LockedUntil != nil && user.LockedUntil.Before(now) {
		user.LockedUntil = nil
		user.FailedAttempts = 0
		user.Status = "active"
		user.IsLocked = false

		go func(uid string, email string) {
			uCtx, uCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer uCancel()
			_, _ = usersColl.UpdateOne(uCtx, bson.M{"email": email}, bson.M{
				"$set": bson.M{
					"locked_until":    nil,
					"failed_attempts": 0,
					"status":          "active",
					"is_locked":       false,
					"updated_at":      time.Now().UTC(),
				},
			})
		}(user.ID.Hex(), user.Email)

		q.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventAccountUnlocked,
			UserID:    user.ID.Hex(),
			Email:     user.Email,
			IPAddress: job.ClientIP,
			UserAgent: job.UserAgent,
			CFRay:     job.CFRay,
			CFCountry: job.CFCountry,
			Severity:  models.SeverityInfo,
			Details:   "Account lock expired; account automatically restored to active status",
			Timestamp: now,
		})
	}

	// 4. Verify Password Credentials
	passwordValid := false
	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)); err == nil {
		passwordValid = true
	} else if user.Password == req.Password {
		// Plaintext fallback for legacy seeded passwords
		passwordValid = true
	}

	if !passwordValid {
		failedCount := user.FailedAttempts + 1
		remainingAttempts := q.maxFailedAttempts - failedCount
		if remainingAttempts < 0 {
			remainingAttempts = 0
		}

		// Account Lockout Threshold Triggered
		if failedCount >= q.maxFailedAttempts {
			lockoutUntil := now.Add(q.lockoutDuration)
			user.LockedUntil = &lockoutUntil
			user.Status = "locked"
			user.IsLocked = true

			// Update MongoDB & Supabase
			if isSupabaseUser && q.storage.Supabase != nil {
				go func() {
					sCtx, sCancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer sCancel()
					_ = q.storage.Supabase.UpdateUserFailedAttempts(sCtx, user.Email, failedCount, &lockoutUntil)
				}()
			}
			go func() {
				uCtx, uCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer uCancel()
				_, _ = usersColl.UpdateOne(uCtx, bson.M{"email": user.Email}, bson.M{
					"$set": bson.M{
						"failed_attempts": failedCount,
						"locked_until":    lockoutUntil,
						"status":          "locked",
						"is_locked":       true,
						"last_failed_at":  now,
						"updated_at":      now,
					},
				})
			}()

			// Cache in Redis for sub-millisecond fast-rejection
			if q.storage.Redis != nil {
				go func() {
					rCtx, rCancel := context.WithTimeout(context.Background(), 1*time.Second)
					defer rCancel()
					_ = q.storage.Redis.Set(rCtx, "account:lockout:"+user.Email, "locked", q.lockoutDuration).Err()
				}()
			}

			q.auditService.LogEvent(&models.AuditLog{
				EventType: models.EventAccountLocked,
				UserID:    user.ID.Hex(),
				Email:     user.Email,
				IPAddress: job.ClientIP,
				UserAgent: job.UserAgent,
				CFRay:     job.CFRay,
				CFCountry: job.CFCountry,
				Severity:  models.SeverityCritical,
				Details:   fmt.Sprintf("Account locked for %d minutes after %d consecutive failed login attempts", int(q.lockoutDuration.Minutes()), failedCount),
				Metadata: map[string]interface{}{
					"failedAttempts": failedCount,
					"lockedUntil":    lockoutUntil.Format(time.RFC3339),
				},
				Timestamp: now,
			})

			return &models.LoginResult{
				Response: &models.LoginResponse{
					Success:            false,
					Message:            fmt.Sprintf("Account locked for %d minutes due to %d consecutive failed login attempts.", int(q.lockoutDuration.Minutes()), failedCount),
					LockedUntil:        &lockoutUntil,
					LockoutRemainingMs: q.lockoutDuration.Milliseconds(),
					RemainingAttempts:  0,
				},
				Error:  errors.New("account locked"),
				Status: http.StatusLocked,
			}
		}

		// Increment failure count in MongoDB & Supabase
		if isSupabaseUser && q.storage.Supabase != nil {
			go func() {
				sCtx, sCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer sCancel()
				_ = q.storage.Supabase.UpdateUserFailedAttempts(sCtx, user.Email, failedCount, nil)
			}()
		}
		go func() {
			uCtx, uCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer uCancel()
			_, _ = usersColl.UpdateOne(uCtx, bson.M{"email": user.Email}, bson.M{
				"$set": bson.M{
					"failed_attempts": failedCount,
					"last_failed_at":  now,
					"updated_at":      now,
				},
			})
		}()

		q.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventLoginFailed,
			UserID:    user.ID.Hex(),
			Email:     user.Email,
			IPAddress: job.ClientIP,
			UserAgent: job.UserAgent,
			CFRay:     job.CFRay,
			CFCountry: job.CFCountry,
			Severity:  models.SeverityWarn,
			Details:   fmt.Sprintf("Failed password attempt (%d/%d before lockout)", failedCount, q.maxFailedAttempts),
			Metadata: map[string]interface{}{
				"failedAttempts":    failedCount,
				"remainingAttempts": remainingAttempts,
			},
			Timestamp: now,
		})

		return &models.LoginResult{
			Response: &models.LoginResponse{
				Success:           false,
				Message:           fmt.Sprintf("Invalid email or password. %d attempt(s) remaining before account lockout.", remainingAttempts),
				RemainingAttempts: remainingAttempts,
			},
			Error:  errors.New("invalid credentials"),
			Status: http.StatusUnauthorized,
		}
	}

	// 5. Successful Authentication: Reset failure counters & clear lockout
	if user.FailedAttempts > 0 || user.LockedUntil != nil || user.IsLocked {
		if isSupabaseUser && q.storage.Supabase != nil {
			go func() {
				sCtx, sCancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer sCancel()
				_ = q.storage.Supabase.ResetUserFailedAttempts(sCtx, user.Email)
			}()
		}

		go func() {
			uCtx, uCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer uCancel()
			_, _ = usersColl.UpdateOne(uCtx, bson.M{"email": user.Email}, bson.M{
				"$set": bson.M{
					"failed_attempts": 0,
					"locked_until":    nil,
					"status":          "active",
					"is_locked":       false,
					"updated_at":      now,
				},
			})
		}()

		if q.storage.Redis != nil {
			go func() {
				rCtx, rCancel := context.WithTimeout(context.Background(), 1*time.Second)
				defer rCancel()
				_ = q.storage.Redis.Del(rCtx, "account:lockout:"+user.Email).Err()
			}()
		}
	}

	// 6. Supabase Primary Identity + UID Assignment -> MongoDB(uid) Sync
	// Flow: user -> login -> supabase (store user & assign uid) -> mongodb(uid) -> dashboard
	if q.storage.Supabase != nil && (!isSupabaseUser || user.UID == "") {
		if assignedUID, supaErr := q.storage.Supabase.UpsertAuthUser(ctx, &user); supaErr == nil && assignedUID != "" {
			user.UID = assignedUID
		} else if supaErr != nil {
			log.Printf("[AuthSync] Supabase upsert warning for %s: %v", user.Email, supaErr)
		}
	}

	uidString := user.UID
	if uidString == "" {
		uidString = user.ID.Hex()
		if uidString == "" || uidString == "000000000000000000000000" {
			uidString = uuid.New().String()
		}
		user.UID = uidString
	}
	if user.Allocations == nil {
		user.Allocations = []string{}
	}

	// Sync canonical Supabase UID and user profile into MongoDB users collection
	syncFields := bson.M{
		"uid":         uidString,
		"email":       user.Email,
		"name":        user.Name,
		"role":        user.Role,
		"status":      "active",
		"is_locked":   false,
		"mfa_enabled": user.MFAEnabled,
		"allocations": user.Allocations,
		"updated_at":  now,
	}
	if user.Password != "" {
		syncFields["password"] = user.Password
	}
	_, _ = usersColl.UpdateOne(
		ctx,
		bson.M{"email": user.Email},
		bson.M{
			"$set":         syncFields,
			"$setOnInsert": bson.M{"created_at": now},
		},
		options.Update().SetUpsert(true),
	)

	// Generate JWT Token with UID and Allocations
	expirationTime := now.Add(24 * time.Hour)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":      uidString,
		"uid":         uidString,
		"sub":         uidString,
		"email":       user.Email,
		"role":        user.Role,
		"name":        user.Name,
		"allocations": user.Allocations,
		"exp":         expirationTime.Unix(),
		"iat":         now.Unix(),
	})

	tokenString, err := token.SignedString(q.jwtSecret)
	if err != nil {
		return &models.LoginResult{
			Response: &models.LoginResponse{
				Success: false,
				Message: "Failed to generate session security token",
			},
			Error:  err,
			Status: http.StatusInternalServerError,
		}
	}

	// Dispatch Audit Log
	q.auditService.LogEvent(&models.AuditLog{
		EventType: models.EventLoginSuccess,
		UserID:    uidString,
		Email:     user.Email,
		IPAddress: job.ClientIP,
		UserAgent: job.UserAgent,
		CFRay:     job.CFRay,
		CFCountry: job.CFCountry,
		Severity:  models.SeverityInfo,
		Details:   fmt.Sprintf("User successfully authenticated into %s role with UID %s", user.Role, uidString),
		Metadata: map[string]interface{}{
			"role":        user.Role,
			"uid":         uidString,
			"allocations": user.Allocations,
		},
		Timestamp: now,
	})

	dashboardRoutes := map[string]string{
		"recorded": "/recorded/dashboard5ak3",
		"parent":   "/parent/parentdashboard",
		"tutor":    "/tutor/tutordashboard",
	}

	redirectTo := dashboardRoutes[user.Role]
	if redirectTo == "" {
		redirectTo = "/" + user.Role
	}

	return &models.LoginResult{
		Response: &models.LoginResponse{
			Success:     true,
			UID:         uidString,
			Token:       tokenString,
			Role:        user.Role,
			Name:        user.Name,
			Email:       user.Email,
			Allocations: user.Allocations,
			RedirectTo:  redirectTo,
			ExpiresAt:   expirationTime.Unix(),
			Message:     "Login successful",
		},
		Error:  nil,
		Status: http.StatusOK,
	}
}

func (q *LoginQueue) Enqueue(
	ctx context.Context,
	req *models.LoginRequest,
	clientIP string,
	userAgent string,
	cfRay string,
	cfCountry string,
) (*models.LoginResponse, int, error) {
	resultChan := make(chan *models.LoginResult, 1)

	job := &LoginJob{
		Ctx:        ctx,
		Request:    req,
		ResultChan: resultChan,
		EnqueuedAt: time.Now(),
		ClientIP:   clientIP,
		UserAgent:  userAgent,
		CFRay:      cfRay,
		CFCountry:  cfCountry,
	}

	// Non-blocking enqueue
	select {
	case q.jobs <- job:
		atomic.AddInt64(&q.pendingJobs, 1)
	default:
		atomic.AddInt64(&q.droppedCount, 1)

		q.auditService.LogEvent(&models.AuditLog{
			EventType: models.EventRateLimitExceeded,
			Email:     req.Email,
			IPAddress: clientIP,
			UserAgent: userAgent,
			CFRay:     cfRay,
			CFCountry: cfCountry,
			Severity:  models.SeverityAlert,
			Details:   "Authentication queue capacity saturated; request rejected with 503",
			Timestamp: time.Now().UTC(),
		})

		return &models.LoginResponse{
			Success: false,
			Message: "Authentication queue is saturated. Please retry in a few moments.",
		}, http.StatusServiceUnavailable, ErrQueueFull
	}

	timeoutTimer := time.NewTimer(q.timeout)
	defer timeoutTimer.Stop()

	select {
	case result := <-resultChan:
		if result.Response != nil {
			result.Response.QueueStats = q.GetStats()
		}
		return result.Response, result.Status, result.Error

	case <-timeoutTimer.C:
		return &models.LoginResponse{
			Success: false,
			Message: "Authentication queue wait timeout exceeded",
		}, http.StatusGatewayTimeout, ErrQueueTimeout

	case <-ctx.Done():
		return &models.LoginResponse{
			Success: false,
			Message: "Client closed connection while in authentication queue",
		}, http.StatusRequestTimeout, ctx.Err()
	}
}

func (q *LoginQueue) GetStats() *models.QueueStats {
	pending := int(atomic.LoadInt64(&q.pendingJobs))
	if pending < 0 {
		pending = 0
	}
	active := int(atomic.LoadInt64(&q.activeWorkers))
	processed := atomic.LoadInt64(&q.processedCount)
	dropped := atomic.LoadInt64(&q.droppedCount)
	totalWait := atomic.LoadInt64(&q.totalWaitTimeMs)

	var avgWait int64 = 0
	if processed > 0 {
		avgWait = totalWait / processed
	}

	return &models.QueueStats{
		QueueDepth:     pending,
		ActiveWorkers:  active,
		MaxCapacity:    q.capacity,
		ProcessedCount: processed,
		DroppedCount:   dropped,
		AverageWaitMs:  avgWait,
	}
}
