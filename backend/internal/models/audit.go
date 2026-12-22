package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Standardized enterprise audit event types
const (
	EventLoginSuccess        = "AUTH_LOGIN_SUCCESS"
	EventLoginFailed         = "AUTH_LOGIN_FAILED"
	EventAccountLocked       = "AUTH_ACCOUNT_LOCKED"
	EventAccountUnlocked     = "AUTH_ACCOUNT_UNLOCKED"
	EventPasswordChanged     = "AUTH_PASSWORD_CHANGE"
	EventMFAEnabled          = "AUTH_MFA_ENABLED"
	EventMFADisabled         = "AUTH_MFA_DISABLED"
	EventSuspiciousActivity  = "AUTH_SUSPICIOUS_ACTIVITY"
	EventRateLimitExceeded   = "AUTH_RATE_LIMIT_EXCEEDED"
)

// Severity levels
const (
	SeverityInfo     = "INFO"
	SeverityWarn     = "WARN"
	SeverityAlert    = "SECURITY_ALERT"
	SeverityCritical = "CRITICAL"
)

type AuditLog struct {
	ID        primitive.ObjectID     `bson:"_id,omitempty" json:"id"`
	EventType string                 `bson:"event_type" json:"eventType"`
	UserID    string                 `bson:"user_id,omitempty" json:"userId,omitempty"`
	Email     string                 `bson:"email" json:"email"`
	IPAddress string                 `bson:"ip_address" json:"ipAddress"`
	UserAgent string                 `bson:"user_agent,omitempty" json:"userAgent,omitempty"`
	CFRay     string                 `bson:"cf_ray,omitempty" json:"cfRay,omitempty"`
	CFCountry string                 `bson:"cf_country,omitempty" json:"cfCountry,omitempty"`
	Severity  string                 `bson:"severity" json:"severity"`
	Details   string                 `bson:"details" json:"details"`
	Metadata  map[string]interface{} `bson:"metadata,omitempty" json:"metadata,omitempty"`
	Timestamp time.Time              `bson:"timestamp" json:"timestamp"`
}

type AuditFilter struct {
	Email     string `form:"email"`
	EventType string `form:"eventType"`
	Severity  string `form:"severity"`
	Limit     int64  `form:"limit"`
	Offset    int64  `form:"offset"`
}

type AuditStats struct {
	TotalEvents        int64 `json:"totalEvents"`
	SuccessfulLogins   int64 `json:"successfulLogins"`
	FailedLogins       int64 `json:"failedLogins"`
	AccountsLocked     int64 `json:"accountsLocked"`
	PasswordChanges    int64 `json:"passwordChanges"`
	MFAEvents          int64 `json:"mfaEvents"`
	SuspiciousEvents   int64 `json:"suspiciousEvents"`
}
