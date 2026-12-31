package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Lesson represents a single video/lecture in a module
type Lesson struct {
	LessonID        string `bson:"lesson_id" json:"lesson_id"`
	Title           string `bson:"title" json:"title"`
	DurationSec     int    `bson:"duration_sec" json:"duration_sec"`
	VideoURL        string `bson:"video_url" json:"video_url"`
	VideoStorageKey string `bson:"video_storage_key,omitempty" json:"video_storage_key,omitempty"`
	Resolution      string `bson:"resolution,omitempty" json:"resolution,omitempty"`
	IsFreeTrial     bool   `bson:"is_free_trial" json:"is_free_trial"`
}

// Module represents a section or chapter inside a course
type Module struct {
	ModuleID       string    `bson:"module_id" json:"module_id"`
	Title          string    `bson:"title" json:"title"`
	Description    string    `bson:"description,omitempty" json:"description,omitempty"`
	CustomFeatures []string  `bson:"custom_features,omitempty" json:"custom_features,omitempty"`
	Order          int       `bson:"order,omitempty" json:"order,omitempty"`
	Lessons        []Lesson  `bson:"lessons" json:"lessons"`
	UpdatedAt      time.Time `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

// CourseRevision stores staged tutor edits after a course has already been published,
// requiring admin approval before overwriting live learner-facing course content.
type CourseRevision struct {
	Title         string    `bson:"title,omitempty" json:"title,omitempty"`
	Subtitle      string    `bson:"subtitle,omitempty" json:"subtitle,omitempty"`
	Level         string    `bson:"level,omitempty" json:"level,omitempty"`
	DurationHours float64   `bson:"duration_hours,omitempty" json:"duration_hours,omitempty"`
	Description   string    `bson:"description,omitempty" json:"description,omitempty"`
	Thumbnail     string    `bson:"thumbnail,omitempty" json:"thumbnail,omitempty"`
	Features      []string  `bson:"features,omitempty" json:"features,omitempty"`
	Syllabus      []Module  `bson:"syllabus,omitempty" json:"syllabus,omitempty"`
	SubmittedAt   time.Time `bson:"submitted_at,omitempty" json:"submitted_at,omitempty"`
	UpdatedAt     time.Time `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

// Course represents an educational curriculum stored in coursedata cluster and displayed on courselms
type Course struct {
	ID                    primitive.ObjectID `bson:"_id,omitempty" json:"id"`
	CourseID              string             `bson:"course_id" json:"course_id"`
	Title                 string             `bson:"title" json:"title"`
	Subtitle              string             `bson:"subtitle,omitempty" json:"subtitle,omitempty"`
	Slug                  string             `bson:"slug" json:"slug"`
	Track                 string             `bson:"track" json:"track"` // strictly "recorded"
	Level                 string             `bson:"level" json:"level"`
	Instructor            string             `bson:"instructor" json:"instructor"`
	PriceINR              float64            `bson:"price_inr" json:"price_inr"`
	OriginalPriceINR      float64            `bson:"original_price_inr,omitempty" json:"original_price_inr,omitempty"`
	LessonsCount          int                `bson:"lessons_count,omitempty" json:"lessons_count,omitempty"`
	DurationHours         float64            `bson:"duration_hours,omitempty" json:"duration_hours,omitempty"`
	SalesCount            int                `bson:"sales_count,omitempty" json:"sales_count,omitempty"`
	TotalRevenueINR       float64            `bson:"total_revenue_inr,omitempty" json:"total_revenue_inr,omitempty"`
	Status                string             `bson:"status,omitempty" json:"status,omitempty"`
	Thumbnail             string             `bson:"thumbnail,omitempty" json:"thumbnail,omitempty"`
	CoverURL              string             `bson:"cover_url,omitempty" json:"cover_url,omitempty"`
	Description           string             `bson:"description,omitempty" json:"description,omitempty"`
	Features              []string           `bson:"features,omitempty" json:"features,omitempty"`
	WatchCompletionRate   float64            `bson:"watch_completion_rate,omitempty" json:"watch_completion_rate,omitempty"`
	Syllabus              []Module           `bson:"syllabus,omitempty" json:"syllabus,omitempty"`
	Modules               []Module           `bson:"modules,omitempty" json:"modules,omitempty"`
	IsPublished           bool               `bson:"is_published" json:"is_published"`
	HasPendingEdits       bool               `bson:"has_pending_edits,omitempty" json:"has_pending_edits,omitempty"`
	EditApprovalStatus    string             `bson:"edit_approval_status,omitempty" json:"edit_approval_status,omitempty"` // "" | pending_edit_approval | approved | rejected
	EditRejectionReason   string             `bson:"edit_rejection_reason,omitempty" json:"edit_rejection_reason,omitempty"`
	PendingRevision       *CourseRevision    `bson:"pending_revision,omitempty" json:"pending_revision,omitempty"`
	Enrollments           int                `bson:"enrollments,omitempty" json:"enrollments,omitempty"`
	Rating                float64            `bson:"rating,omitempty" json:"rating,omitempty"`
	EnableWatermarking    bool               `bson:"enable_watermarking,omitempty" json:"enable_watermarking,omitempty"`
	MaxConcurrentStreams  int                `bson:"max_concurrent_streams,omitempty" json:"max_concurrent_streams,omitempty"`
	AllowOfflineDownloads bool               `bson:"allow_offline_downloads,omitempty" json:"allow_offline_downloads,omitempty"`
	CreatedAt             time.Time          `bson:"created_at" json:"created_at"`
	UpdatedAt             time.Time          `bson:"updated_at" json:"updated_at"`
}
