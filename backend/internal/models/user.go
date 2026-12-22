package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

type User struct {
	ID             primitive.ObjectID `bson:"_id,omitempty" json:"id"`
	UID            string             `bson:"uid,omitempty" json:"uid"` // Supabase UUID
	Email          string             `bson:"email" json:"email"`
	Password       string             `bson:"password" json:"-"`
	Role           string             `bson:"role" json:"role"` // batch | personal | recorded | parent
	Name           string             `bson:"name" json:"name"`
	Age            int                `bson:"age,omitempty" json:"age,omitempty"`
	Status         string             `bson:"status" json:"status"` // active | locked | suspended
	IsLocked       bool               `bson:"is_locked" json:"isLocked"`
	FailedAttempts int                `bson:"failed_attempts" json:"failedAttempts"`
	LockedUntil    *time.Time         `bson:"locked_until,omitempty" json:"lockedUntil,omitempty"`
	LastFailedAt   *time.Time         `bson:"last_failed_at,omitempty" json:"lastFailedAt,omitempty"`
	MFAEnabled     bool               `bson:"mfa_enabled" json:"mfaEnabled"`
	MFASecret      string             `bson:"mfa_secret,omitempty" json:"-"`
	Allocations    []string           `bson:"allocations,omitempty" json:"allocations,omitempty"`
	CreatedAt      time.Time          `bson:"created_at" json:"createdAt"`
	UpdatedAt      time.Time          `bson:"updated_at" json:"updatedAt"`
}

type ResourceAllocation struct {
	ID          string     `json:"id"`
	UID         string     `json:"uid"`
	ResourceType string    `json:"resourceType"` // 'batch', 'personal', 'recorded', 'course', 'material', 'test', 'video'
	ResourceID   string    `json:"resourceId"`
	AccessLevel  string    `json:"accessLevel"`  // 'read', 'write', 'full'
	GrantedAt    time.Time `json:"grantedAt"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
}

type LoginRequest struct {
	Email    string `json:"email" binding:"required,email"`
	Password string `json:"password" binding:"required"`
}

type PasswordChangeRequest struct {
	CurrentPassword string `json:"currentPassword" binding:"required"`
	NewPassword     string `json:"newPassword" binding:"required,min=6"`
}

type MFAToggleRequest struct {
	Enable bool   `json:"enable"`
	Code   string `json:"code,omitempty"`
}

type AccountLockToggleRequest struct {
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
	IsLocked *bool  `json:"is_locked"`
	Status   string `json:"status"`
}

type QueueStats struct {
	QueueDepth     int   `json:"queueDepth"`
	ActiveWorkers  int   `json:"activeWorkers"`
	MaxCapacity    int   `json:"maxCapacity"`
	ProcessedCount int64 `json:"processedCount"`
	DroppedCount   int64 `json:"droppedCount"`
	AverageWaitMs  int64 `json:"averageWaitMs"`
}

type LoginResponse struct {
	Success            bool        `json:"success"`
	UID                string      `json:"uid,omitempty"`
	Token              string      `json:"token,omitempty"`
	Role               string      `json:"role,omitempty"`
	Name               string      `json:"name,omitempty"`
	Email              string      `json:"email,omitempty"`
	Allocations        []string    `json:"allocations,omitempty"`
	RedirectTo         string      `json:"redirectTo,omitempty"`
	ExpiresAt          int64       `json:"expiresAt,omitempty"`
	QueueStats         *QueueStats `json:"queueStats,omitempty"`
	Message            string      `json:"message,omitempty"`
	RemainingAttempts  int         `json:"remainingAttempts,omitempty"`
	LockedUntil        *time.Time  `json:"lockedUntil,omitempty"`
	LockoutRemainingMs int64       `json:"lockoutRemainingMs,omitempty"`
}

type LoginResult struct {
	Response *LoginResponse
	Error    error
	Status   int
}
