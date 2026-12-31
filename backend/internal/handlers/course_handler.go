package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"courselms/backend/internal/database"
	"courselms/backend/internal/models"
	"courselms/backend/internal/security"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type CourseHandler struct {
	storage   *database.Storage
	jwtSecret string
}

func NewCourseHandler(storage *database.Storage, jwtSecret string) *CourseHandler {
	return &CourseHandler{
		storage:   storage,
		jwtSecret: jwtSecret,
	}
}

// ListCourses returns all active recorded courses from the coursedata cluster.
// Checks local Redis cache first; caches MongoDB results with 30-min TTL.
func (h *CourseHandler) ListCourses(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	track := c.Query("track")
	if track == "batch" || track == "personal" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   "Batch and personal data routes have been removed. Only recorded courses are supported.",
		})
		return
	}

	onlyPublished := c.Query("published")
	cacheKey := fmt.Sprintf("cache:courses:list:pub=%s", onlyPublished)

	// 1. Try Redis cache
	if h.storage.Redis != nil {
		if raw, err := h.storage.Redis.Get(ctx, cacheKey).Result(); err == nil && raw != "" {
			var cached []models.Course
			if json.Unmarshal([]byte(raw), &cached) == nil && len(cached) > 0 {
				c.Header("X-Cache-Status", "HIT-REDIS")
				c.JSON(http.StatusOK, gin.H{
					"success":  true,
					"count":    len(cached),
					"database": "courselms (coursedata.cvfeuhz.mongodb.net)",
					"source":   "redis_cache",
					"courses":  cached,
				})
				return
			}
		}
	}

	filter := bson.M{"track": "recorded"}
	if onlyPublished == "true" {
		filter["is_published"] = true
	}

	coursesColl := h.storage.CourseDataDB.Collection("courses")
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := coursesColl.Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Database error fetching courses: " + err.Error(),
		})
		return
	}
	defer cursor.Close(ctx)

	var courses []models.Course
	if err := cursor.All(ctx, &courses); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to decode courses: " + err.Error(),
		})
		return
	}
	if courses == nil {
		courses = []models.Course{}
	}

	// Cache in Redis for 30 minutes
	if h.storage.Redis != nil && len(courses) > 0 {
		if encoded, err := json.Marshal(courses); err == nil {
			_ = h.storage.Redis.Set(ctx, cacheKey, string(encoded), 30*time.Minute).Err()
		}
	}

	c.Header("X-Cache-Status", "MISS-FETCHED-MONGODB")
	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"count":    len(courses),
		"database": "courselms (coursedata.cvfeuhz.mongodb.net)",
		"source":   "mongodb_live",
		"courses":  courses,
	})
}

// GetCourse fetches a single course by course_id or slug from the coursedata cluster
func (h *CourseHandler) GetCourse(c *gin.Context) {
	idOrSlug := c.Param("id")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	cacheKey := fmt.Sprintf("cache:courses:item:%s", idOrSlug)
	if h.storage.Redis != nil {
		if raw, err := h.storage.Redis.Get(ctx, cacheKey).Result(); err == nil && raw != "" {
			var cached models.Course
			if json.Unmarshal([]byte(raw), &cached) == nil && cached.CourseID != "" {
				c.Header("X-Cache-Status", "HIT-REDIS")
				c.JSON(http.StatusOK, gin.H{
					"success":  true,
					"database": "courselms (coursedata.cvfeuhz.mongodb.net)",
					"source":   "redis_cache",
					"course":   cached,
				})
				return
			}
		}
	}

	filter := bson.M{
		"$or": []bson.M{
			{"course_id": idOrSlug},
			{"slug": idOrSlug},
		},
	}

	var course models.Course
	err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, filter).Decode(&course)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusNotFound, gin.H{
				"success": false,
				"error":   "Course not found",
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Database error: " + err.Error(),
		})
		return
	}

	if h.storage.Redis != nil {
		if encoded, err := json.Marshal(course); err == nil {
			_ = h.storage.Redis.Set(ctx, cacheKey, string(encoded), 30*time.Minute).Err()
		}
	}

	c.Header("X-Cache-Status", "MISS-FETCHED-MONGODB")
	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"database": "courselms (coursedata.cvfeuhz.mongodb.net)",
		"source":   "mongodb_live",
		"course":   course,
	})
}

type QuizGradeSubmission struct {
	UID          string  `json:"uid,omitempty"`
	CourseID     string  `json:"courseId" binding:"required"`
	ChapterID    string  `json:"chapterId" binding:"required"`
	ScorePercent float64 `json:"scorePercent"`
}

// SubmitChapterQuizGrade evaluates the 70% pass criteria, encrypts the grade with AES-256-GCM,
// persists it to CourseProgress & Redis, and returns an encrypted grade token for the course page.
func (h *CourseHandler) SubmitChapterQuizGrade(c *gin.Context) {
	var req QuizGradeSubmission
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid quiz submission payload (courseId and chapterId required)",
		})
		return
	}

	uid := req.UID
	if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
		if s, ok := ctxUID.(string); ok && s != "" {
			uid = s
		}
	}
	if uid == "" {
		uid = "default-recorded-user"
	}

	const passThreshold = 70.0
	passed := req.ScorePercent >= passThreshold

	payload := security.GradePayload{
		UID:          uid,
		CourseID:     req.CourseID,
		ChapterID:    req.ChapterID,
		GradePercent: req.ScorePercent,
		Passed:       passed,
		IssuedAt:     time.Now().UTC().Unix(),
	}

	encryptedToken, err := security.EncryptGradePayload(h.jwtSecret, payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to encrypt grade payload",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	// Store encrypted grade in CourseProgress MongoDB
	if h.storage.CourseProgress != nil {
		progressColl := h.storage.CourseProgress.Collection("chapter_quiz_grades")
		_, _ = progressColl.UpdateOne(
			ctx,
			bson.M{"uid": uid, "course_id": req.CourseID, "chapter_id": req.ChapterID},
			bson.M{
				"$set": bson.M{
					"uid":             uid,
					"course_id":       req.CourseID,
					"chapter_id":      req.ChapterID,
					"encrypted_grade": encryptedToken,
					"passed":          passed,
					"updated_at":      time.Now().UTC(),
				},
			},
			options.Update().SetUpsert(true),
		)
	}

	// Cache encrypted grade token in Redis
	if h.storage.Redis != nil {
		redisKey := fmt.Sprintf("grade:enc:%s:%s:%s", uid, req.CourseID, req.ChapterID)
		_ = h.storage.Redis.Set(ctx, redisKey, encryptedToken, 24*time.Hour).Err()
	}

	c.JSON(http.StatusOK, gin.H{
		"success":             true,
		"uid":                 uid,
		"courseId":            req.CourseID,
		"chapterId":           req.ChapterID,
		"scorePercent":        req.ScorePercent,
		"passThreshold":       passThreshold,
		"passed":              passed,
		"unlockGranted":       passed,
		"encryption":          "AES-256-GCM",
		"encryptedGradeToken": encryptedToken,
		"message": func() string {
			if passed {
				return fmt.Sprintf("Quiz passed (%.0f%% >= 70%%). Encrypted grade issued to unlock next lesson.", req.ScorePercent)
			}
			return fmt.Sprintf("Score %.0f%% is below the 70%% pass criteria. Next lesson remains locked.", req.ScorePercent)
		}(),
	})
}

// GetCourseUnlockStatus decrypts the server-side AES-256-GCM grade token (from query/header/DB/Redis)
// and returns whether the next lesson is unlocked for the user.
func (h *CourseHandler) GetCourseUnlockStatus(c *gin.Context) {
	courseID := c.DefaultQuery("courseId", "FRENCH-A2-MASTER")
	chapterID := c.DefaultQuery("chapterId", "module-3")
	token := c.Query("token")
	if token == "" {
		token = c.GetHeader("X-Encrypted-Grade")
	}

	uid := c.DefaultQuery("uid", "")
	if ctxUID, exists := c.Get("uid"); exists && ctxUID != nil {
		if s, ok := ctxUID.(string); ok && s != "" {
			uid = s
		}
	}
	if uid == "" {
		uid = "default-recorded-user"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	// Fallback to Redis or CourseProgress MongoDB if token not passed directly
	if token == "" && h.storage.Redis != nil {
		redisKey := fmt.Sprintf("grade:enc:%s:%s:%s", uid, courseID, chapterID)
		if val, err := h.storage.Redis.Get(ctx, redisKey).Result(); err == nil && val != "" {
			token = val
		}
	}
	if token == "" && h.storage.CourseProgress != nil {
		var doc struct {
			EncryptedGrade string `bson:"encrypted_grade"`
		}
		err := h.storage.CourseProgress.Collection("chapter_quiz_grades").FindOne(
			ctx,
			bson.M{"uid": uid, "course_id": courseID, "chapter_id": chapterID},
		).Decode(&doc)
		if err == nil && doc.EncryptedGrade != "" {
			token = doc.EncryptedGrade
		}
	}

	if token == "" {
		c.JSON(http.StatusOK, gin.H{
			"success":           true,
			"courseId":          courseID,
			"chapterId":         chapterID,
			"unlocked":          false,
			"gradePercent":      0,
			"passThreshold":     70,
			"encryptedVerified": false,
			"message":           "No chapter quiz grade found. Complete the chapter quiz with >= 70% to unlock the next lesson.",
		})
		return
	}

	payload, err := security.DecryptGradePayload(h.jwtSecret, token)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success":           false,
			"unlocked":          false,
			"encryptedVerified": false,
			"message":           "Failed to decrypt/verify server grade token: " + err.Error(),
		})
		return
	}

	unlocked := payload.Passed && payload.GradePercent >= 70.0
	c.JSON(http.StatusOK, gin.H{
		"success":           true,
		"uid":               payload.UID,
		"courseId":          payload.CourseID,
		"chapterId":         payload.ChapterID,
		"unlocked":          unlocked,
		"gradePercent":      payload.GradePercent,
		"passThreshold":     70,
		"encryption":        "AES-256-GCM",
		"encryptedVerified": true,
		"message": func() string {
			if unlocked {
				return fmt.Sprintf("Server decrypted grade %.0f%% (>= 70%%). Next lesson unlocked!", payload.GradePercent)
			}
			return fmt.Sprintf("Server decrypted grade %.0f%% (< 70%%). Next lesson remains locked.", payload.GradePercent)
		}(),
	})
}

// GetCourseLicenseAndRoadmap fetches the course license, modules, activities, benefits, and locked roadmap from CourseDataDB
func (h *CourseHandler) GetCourseLicenseAndRoadmap(c *gin.Context) {
	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
		})
		return
	}

	track := c.DefaultQuery("track", "japanese")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()

	var licenseDoc bson.M
	err := h.storage.CourseDataDB.Collection("course_licenses").FindOne(ctx, bson.M{"track_key": track}).Decode(&licenseDoc)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"license": licenseDoc,
	})
}

// TutorCourseSummary represents a course visible to its tutor without exposing pricing or exact purchase counts.
type TutorCourseSummary struct {
	ID                 string   `json:"id"`
	CourseID           string   `json:"course_id"`
	Title              string   `json:"title"`
	Subtitle           string   `json:"subtitle,omitempty"`
	Slug               string   `json:"slug"`
	Level              string   `json:"level"`
	Instructor         string   `json:"instructor"`
	LessonsCount       int      `json:"lessons_count"`
	ModuleCount        int      `json:"module_count"`
	DurationHours      float64  `json:"duration_hours,omitempty"`
	Features           []string `json:"features,omitempty"`
	Status             string   `json:"status,omitempty"`
	IsPublished        bool     `json:"is_published"`
	HasPendingEdits    bool     `json:"has_pending_edits,omitempty"`
	EditApprovalStatus string   `json:"edit_approval_status,omitempty"`
	PurchasedDisplay   string   `json:"purchased_display"`
}

func formatRoundedPurchaseCount(count int) string {
	if count <= 0 {
		return "0"
	}
	if count < 10 {
		return "< 10"
	}
	bucket := (count / 10) * 10
	return fmt.Sprintf("%d+", bucket)
}

// GetTutorCourses returns only published recorded courses authored by the authenticated tutor
// along with rounded purchase counts (e.g. "10+", "20+") so exact user counts are not exposed.
func (h *CourseHandler) GetTutorCourses(c *gin.Context) {
	roleVal, _ := c.Get("userRole")
	role, _ := roleVal.(string)
	if !strings.EqualFold(strings.TrimSpace(role), "tutor") {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "Tutor access required",
		})
		return
	}

	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"error":   "Course database unavailable",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	emailVal, _ := c.Get("userEmail")
	email, _ := emailVal.(string)
	nameVal, _ := c.Get("userName")
	tutorName, _ := nameVal.(string)

	if h.storage.Mongo != nil && (uid != "" || email != "") {
		orFilters := make([]bson.M, 0, 2)
		if uid != "" {
			orFilters = append(orFilters, bson.M{"uid": uid})
		}
		if email != "" {
			orFilters = append(orFilters, bson.M{"email": strings.ToLower(strings.TrimSpace(email))})
		}
		var tutorUser models.User
		if err := h.storage.Mongo.Collection("users").FindOne(ctx, bson.M{"$or": orFilters}).Decode(&tutorUser); err == nil {
			if strings.TrimSpace(tutorUser.Name) != "" {
				tutorName = tutorUser.Name
			}
		}
	}

	tutorName = strings.TrimSpace(tutorName)
	if tutorName == "" {
		c.JSON(http.StatusOK, gin.H{
			"success":                 true,
			"tutor_name":              "",
			"total_purchased_display": "0",
			"courses":                 []TutorCourseSummary{},
		})
		return
	}

	includeUnpublished := strings.EqualFold(strings.TrimSpace(c.Query("include_unpublished")), "true")
	filter := bson.M{
		"track":      "recorded",
		"instructor": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
	}
	if !includeUnpublished {
		filter["is_published"] = true
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := h.storage.CourseDataDB.Collection("courses").Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Database error fetching tutor courses: " + err.Error(),
		})
		return
	}
	defer cursor.Close(ctx)

	var courses []models.Course
	if err := cursor.All(ctx, &courses); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"error":   "Failed to decode tutor courses: " + err.Error(),
		})
		return
	}

	summaries := make([]TutorCourseSummary, 0, len(courses))
	totalPurchased := 0

	for _, course := range courses {
		rawCount := course.SalesCount
		if course.Enrollments > rawCount {
			rawCount = course.Enrollments
		}

		if h.storage.Mongo != nil {
			tokens := make([]string, 0, 3)
			for _, candidate := range []string{course.CourseID, course.Slug, course.Title} {
				if trimmed := strings.TrimSpace(candidate); trimmed != "" {
					tokens = append(tokens, trimmed)
				}
			}
			if len(tokens) > 0 {
				userFilter := bson.M{
					"allocations": bson.M{"$in": tokens},
					"role":        bson.M{"$nin": []string{"tutor", "admin", "superadmin"}},
				}
				if allocCount, err := h.storage.Mongo.Collection("users").CountDocuments(ctx, userFilter); err == nil {
					if int(allocCount) > rawCount {
						rawCount = int(allocCount)
					}
				}
			}
		}

		totalPurchased += rawCount
		status := course.Status
		if status == "" {
			if course.IsPublished {
				status = "published"
			} else {
				status = "pending_approval"
			}
		}

		modCount := len(course.Syllabus)
		if modCount == 0 {
			modCount = len(course.Modules)
		}

		summaries = append(summaries, TutorCourseSummary{
			ID:                 course.ID.Hex(),
			CourseID:           course.CourseID,
			Title:              course.Title,
			Subtitle:           course.Subtitle,
			Slug:               course.Slug,
			Level:              course.Level,
			Instructor:         course.Instructor,
			LessonsCount:       course.LessonsCount,
			ModuleCount:        modCount,
			DurationHours:      course.DurationHours,
			Features:           course.Features,
			Status:             status,
			IsPublished:        course.IsPublished,
			HasPendingEdits:    course.HasPendingEdits,
			EditApprovalStatus: course.EditApprovalStatus,
			PurchasedDisplay:   formatRoundedPurchaseCount(rawCount),
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success":                 true,
		"tutor_name":              tutorName,
		"tutor_create_enabled":    h.getTutorCreateEnabled(ctx),
		"total_purchased_display": formatRoundedPurchaseCount(totalPurchased),
		"courses":                 summaries,
	})
}

type tutorCreateGlobalConfigDoc struct {
	ID                 string `bson:"_id"`
	TutorCreateEnabled *bool  `bson:"tutor_create_enabled"`
}

func (h *CourseHandler) getTutorCreateEnabled(ctx context.Context) bool {
	if h.storage == nil || h.storage.Mongo == nil {
		return true
	}
	var cfg tutorCreateGlobalConfigDoc
	if err := h.storage.Mongo.Collection("settings").FindOne(ctx, bson.M{"_id": "global_config"}).Decode(&cfg); err == nil {
		if cfg.TutorCreateEnabled != nil {
			return *cfg.TutorCreateEnabled
		}
	}
	return true
}

// GetTutorCreateStatus returns whether tutor content creation is enabled or disabled in MongoDB settings.
func (h *CourseHandler) GetTutorCreateStatus(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	enabled := h.getTutorCreateEnabled(ctx)
	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"enabled":              enabled,
		"tutor_create_enabled": enabled,
		"status":               map[bool]string{true: "enabled", false: "disabled"}[enabled],
	})
}

// SetTutorCreateStatus enables or disables tutor content creation from admin (fledgemaster).
func (h *CourseHandler) SetTutorCreateStatus(c *gin.Context) {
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

	_, err := h.storage.Mongo.Collection("settings").UpdateOne(
		ctx,
		bson.M{"_id": "global_config"},
		bson.M{
			"$set": bson.M{
				"tutor_create_enabled": enabled,
				"updated_at":           time.Now(),
				"updated_by":           strings.TrimSpace(req.UpdatedBy),
			},
		},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update tutor create status"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"enabled":              enabled,
		"tutor_create_enabled": enabled,
		"status":               map[bool]string{true: "enabled", false: "disabled"}[enabled],
	})
}

// TutorCourseResource represents an assessment, material, or practice item scoped to a tutor's own course and module.
type TutorCourseResource struct {
	ID             primitive.ObjectID `bson:"_id,omitempty" json:"id"`
	Type           string             `bson:"type" json:"type"` // assessment | materials | practice
	CourseID       string             `bson:"course_id" json:"course_id"`
	CourseTitle    string             `bson:"course_title" json:"course_title"`
	ModuleID       string             `bson:"module_id,omitempty" json:"module_id,omitempty"`
	ModuleTitle    string             `bson:"module_title,omitempty" json:"module_title,omitempty"`
	TutorName      string             `bson:"tutor_name" json:"tutor_name"`
	Title          string             `bson:"title" json:"title"`
	Description    string             `bson:"description,omitempty" json:"description,omitempty"`
	ResourceURL    string             `bson:"resource_url,omitempty" json:"resource_url,omitempty"`
	Category       string             `bson:"category,omitempty" json:"category,omitempty"`
	Difficulty     string             `bson:"difficulty,omitempty" json:"difficulty,omitempty"`
	PassingScore   int                `bson:"passing_score,omitempty" json:"passing_score,omitempty"`
	DurationMins   int                `bson:"duration_mins,omitempty" json:"duration_mins,omitempty"`
	ApprovalStatus string             `bson:"approval_status,omitempty" json:"approval_status,omitempty"` // active | pending_edit_approval | rejected
	CreatedAt      time.Time          `bson:"created_at" json:"created_at"`
	UpdatedAt      time.Time          `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

func (h *CourseHandler) resolveTutorIdentity(ctx context.Context, c *gin.Context) (string, bool) {
	roleVal, _ := c.Get("userRole")
	role, _ := roleVal.(string)
	if !strings.EqualFold(strings.TrimSpace(role), "tutor") {
		return "", false
	}

	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	emailVal, _ := c.Get("userEmail")
	email, _ := emailVal.(string)
	nameVal, _ := c.Get("userName")
	tutorName, _ := nameVal.(string)

	if h.storage.Mongo != nil && (uid != "" || email != "") {
		orFilters := make([]bson.M, 0, 2)
		if uid != "" {
			orFilters = append(orFilters, bson.M{"uid": uid})
		}
		if email != "" {
			orFilters = append(orFilters, bson.M{"email": strings.ToLower(strings.TrimSpace(email))})
		}
		var tutorUser models.User
		if err := h.storage.Mongo.Collection("users").FindOne(ctx, bson.M{"$or": orFilters}).Decode(&tutorUser); err == nil {
			if strings.TrimSpace(tutorUser.Name) != "" {
				tutorName = tutorUser.Name
			}
		}
	}
	return strings.TrimSpace(tutorName), true
}

// GetTutorResources lists assessment, material, or practice items belonging to the authenticated tutor's own published courses.
func (h *CourseHandler) GetTutorResources(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	if h.storage.CourseDataDB == nil || tutorName == "" {
		c.JSON(http.StatusOK, gin.H{"success": true, "items": []TutorCourseResource{}})
		return
	}

	resType := strings.TrimSpace(strings.ToLower(c.Query("type")))
	courseID := strings.TrimSpace(c.Query("course_id"))
	moduleID := strings.TrimSpace(c.Query("module_id"))

	filter := bson.M{
		"tutor_name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
	}
	if resType != "" {
		filter["type"] = resType
	}
	if courseID != "" {
		filter["course_id"] = courseID
	}
	if moduleID != "" {
		filter["module_id"] = moduleID
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cur, err := h.storage.CourseDataDB.Collection("tutor_course_resources").Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to fetch tutor resources"})
		return
	}
	defer cur.Close(ctx)

	var items []TutorCourseResource
	if err := cur.All(ctx, &items); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to decode tutor resources"})
		return
	}
	if items == nil {
		items = []TutorCourseResource{}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"tutor_create_enabled": h.getTutorCreateEnabled(ctx),
		"items":                items,
	})
}

// CreateTutorResource adds an assessment, material, or practice item for one of the tutor's own published courses.
func (h *CourseHandler) CreateTutorResource(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "Tutor content creation is currently disabled by admin.",
		})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	if h.storage.CourseDataDB == nil || tutorName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Tutor profile or database unavailable"})
		return
	}

	var req struct {
		Type         string `json:"type" binding:"required"`
		CourseID     string `json:"course_id" binding:"required"`
		ModuleID     string `json:"module_id"`
		ModuleTitle  string `json:"module_title"`
		Title        string `json:"title" binding:"required"`
		Description  string `json:"description"`
		ResourceURL  string `json:"resource_url"`
		Category     string `json:"category"`
		Difficulty   string `json:"difficulty"`
		PassingScore int    `json:"passing_score"`
		DurationMins int    `json:"duration_mins"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Type, course_id, and title are required"})
		return
	}

	resType := strings.TrimSpace(strings.ToLower(req.Type))
	if resType != "assessment" && resType != "materials" && resType != "practice" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid resource type"})
		return
	}

	// Verify the selected course belongs to this tutor (allows both draft/setup courses and published courses)
	var course models.Course
	courseFilter := bson.M{
		"course_id":  strings.TrimSpace(req.CourseID),
		"track":      "recorded",
		"instructor": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
	}
	if err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, courseFilter).Decode(&course); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Course not found among your courses"})
		return
	}

	approvalStatus := "active"
	if course.IsPublished {
		approvalStatus = "pending_edit_approval"
		_, _ = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"has_pending_edits":    true,
				"edit_approval_status": "pending_edit_approval",
				"updated_at":           time.Now(),
			}},
		)
	}

	now := time.Now()
	doc := TutorCourseResource{
		Type:           resType,
		CourseID:       course.CourseID,
		CourseTitle:    course.Title,
		ModuleID:       strings.TrimSpace(req.ModuleID),
		ModuleTitle:    strings.TrimSpace(req.ModuleTitle),
		TutorName:      tutorName,
		Title:          strings.TrimSpace(req.Title),
		Description:    strings.TrimSpace(req.Description),
		ResourceURL:    strings.TrimSpace(req.ResourceURL),
		Category:       strings.TrimSpace(req.Category),
		Difficulty:     strings.TrimSpace(req.Difficulty),
		PassingScore:   req.PassingScore,
		DurationMins:   req.DurationMins,
		ApprovalStatus: approvalStatus,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	res, err := h.storage.CourseDataDB.Collection("tutor_course_resources").InsertOne(ctx, doc)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save resource"})
		return
	}
	if oid, ok := res.InsertedID.(primitive.ObjectID); ok {
		doc.ID = oid
	}

	c.JSON(http.StatusCreated, gin.H{
		"success":                 true,
		"requires_admin_approval": course.IsPublished,
		"saved_at":                now.UTC().Format(time.RFC3339),
		"item":                    doc,
	})
}

// UpdateTutorResource auto-saves/edits a module-scoped assessment, material, or practice item.
func (h *CourseHandler) UpdateTutorResource(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "Tutor content editing is currently disabled by admin.",
		})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	oid, err := primitive.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid resource id"})
		return
	}

	var existing TutorCourseResource
	filter := bson.M{
		"_id":        oid,
		"tutor_name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
	}
	if err := h.storage.CourseDataDB.Collection("tutor_course_resources").FindOne(ctx, filter).Decode(&existing); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Resource not found"})
		return
	}

	var req struct {
		Title        *string `json:"title"`
		Description  *string `json:"description"`
		ResourceURL  *string `json:"resource_url"`
		Category     *string `json:"category"`
		Difficulty   *string `json:"difficulty"`
		PassingScore *int    `json:"passing_score"`
		DurationMins *int    `json:"duration_mins"`
		ModuleID     *string `json:"module_id"`
		ModuleTitle  *string `json:"module_title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid update payload"})
		return
	}

	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		existing.Title = strings.TrimSpace(*req.Title)
	}
	if req.Description != nil {
		existing.Description = strings.TrimSpace(*req.Description)
	}
	if req.ResourceURL != nil {
		existing.ResourceURL = strings.TrimSpace(*req.ResourceURL)
	}
	if req.Category != nil {
		existing.Category = strings.TrimSpace(*req.Category)
	}
	if req.Difficulty != nil {
		existing.Difficulty = strings.TrimSpace(*req.Difficulty)
	}
	if req.PassingScore != nil {
		existing.PassingScore = *req.PassingScore
	}
	if req.DurationMins != nil {
		existing.DurationMins = *req.DurationMins
	}
	if req.ModuleID != nil {
		existing.ModuleID = strings.TrimSpace(*req.ModuleID)
	}
	if req.ModuleTitle != nil {
		existing.ModuleTitle = strings.TrimSpace(*req.ModuleTitle)
	}

	var parentCourse models.Course
	_ = h.storage.CourseDataDB.Collection("courses").FindOne(ctx, bson.M{"course_id": existing.CourseID}).Decode(&parentCourse)
	if parentCourse.IsPublished {
		existing.ApprovalStatus = "pending_edit_approval"
		_, _ = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": parentCourse.ID},
			bson.M{"$set": bson.M{
				"has_pending_edits":    true,
				"edit_approval_status": "pending_edit_approval",
				"updated_at":           time.Now(),
			}},
		)
	} else {
		existing.ApprovalStatus = "active"
	}

	existing.UpdatedAt = time.Now()
	_, err = h.storage.CourseDataDB.Collection("tutor_course_resources").UpdateOne(
		ctx,
		bson.M{"_id": oid},
		bson.M{"$set": bson.M{
			"title":           existing.Title,
			"description":     existing.Description,
			"resource_url":    existing.ResourceURL,
			"category":        existing.Category,
			"difficulty":      existing.Difficulty,
			"passing_score":   existing.PassingScore,
			"duration_mins":   existing.DurationMins,
			"module_id":       existing.ModuleID,
			"module_title":    existing.ModuleTitle,
			"approval_status": existing.ApprovalStatus,
			"updated_at":      existing.UpdatedAt,
		}},
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save changes"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":                 true,
		"requires_admin_approval": parentCourse.IsPublished,
		"saved_at":                existing.UpdatedAt.UTC().Format(time.RFC3339),
		"item":                    existing,
	})
}

// DeleteTutorResource removes a tutor-owned assessment, material, or practice item.
func (h *CourseHandler) DeleteTutorResource(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	oid, err := primitive.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid resource id"})
		return
	}

	filter := bson.M{
		"_id":        oid,
		"tutor_name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
	}
	delRes, err := h.storage.CourseDataDB.Collection("tutor_course_resources").DeleteOne(ctx, filter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to delete resource"})
		return
	}
	if delRes.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Resource not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}

func slugifyCourseTitle(title string) string {
	lower := strings.ToLower(strings.TrimSpace(title))
	re := regexp.MustCompile(`[^a-z0-9]+`)
	slug := strings.Trim(re.ReplaceAllString(lower, "-"), "-")
	if slug == "" {
		slug = "course"
	}
	return fmt.Sprintf("%s-%d", slug, time.Now().Unix()%100000)
}

func (h *CourseHandler) invalidateCourseListCache(ctx context.Context) {
	if h.storage == nil || h.storage.Redis == nil {
		return
	}
	_ = h.storage.Redis.Del(ctx, "cache:courses:list:pub=", "cache:courses:list:pub=true", "cache:courses:list:pub=false").Err()
}

// CreateTutorCourse submits a new recorded course by the authenticated tutor to admin for approval.
// Tutors cannot set pricing or publish directly; is_published remains false until admin approves.
func (h *CourseHandler) CreateTutorCourse(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"error":   "Tutor course creation is currently disabled by admin.",
		})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	if h.storage.CourseDataDB == nil || tutorName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Tutor profile or database unavailable"})
		return
	}

	var req struct {
		Title         string  `json:"title" binding:"required"`
		Subtitle      string  `json:"subtitle"`
		Level         string  `json:"level"`
		LessonsCount  int     `json:"lessons_count"`
		DurationHours float64 `json:"duration_hours"`
		Description   string  `json:"description"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Course title is required"})
		return
	}

	slug := slugifyCourseTitle(req.Title)
	courseID := "crs_" + slug
	level := strings.TrimSpace(req.Level)
	if level == "" {
		level = "Beginner"
	}

	now := time.Now()
	courseDoc := models.Course{
		CourseID:      courseID,
		Title:         strings.TrimSpace(req.Title),
		Subtitle:      strings.TrimSpace(req.Subtitle),
		Slug:          slug,
		Track:         "recorded",
		Level:         level,
		Instructor:    tutorName,
		LessonsCount:  req.LessonsCount,
		DurationHours: req.DurationHours,
		Status:        "pending_approval",
		Description:   strings.TrimSpace(req.Description),
		IsPublished:   false,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	res, err := h.storage.CourseDataDB.Collection("courses").InsertOne(ctx, courseDoc)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to submit course for approval"})
		return
	}
	if oid, ok := res.InsertedID.(primitive.ObjectID); ok {
		courseDoc.ID = oid
	}
	h.invalidateCourseListCache(ctx)

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"message": "Course submitted to admin for approval.",
		"course": TutorCourseSummary{
			ID:               courseDoc.ID.Hex(),
			CourseID:         courseDoc.CourseID,
			Title:            courseDoc.Title,
			Subtitle:         courseDoc.Subtitle,
			Slug:             courseDoc.Slug,
			Level:            courseDoc.Level,
			Instructor:       courseDoc.Instructor,
			LessonsCount:     courseDoc.LessonsCount,
			DurationHours:    courseDoc.DurationHours,
			Status:           courseDoc.Status,
			IsPublished:      false,
			PurchasedDisplay: "0",
		},
	})
}

func (h *CourseHandler) rejectNonAdminJWT(c *gin.Context) bool {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	if authHeader == "" {
		return false
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenStr == authHeader || tokenStr == "" {
		return false
	}
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return []byte(h.jwtSecret), nil
	})
	if err != nil || !token.Valid {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "error": "Invalid token"})
		return true
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "error": "Invalid token claims"})
		return true
	}
	role, _ := claims["role"].(string)
	if !strings.EqualFold(role, "admin") && !strings.EqualFold(role, "superadmin") {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Admin-only access required to publish or remove courses"})
		return true
	}
	return false
}

// AdminListPendingCourses lists courses awaiting admin approval (fledgemaster admin).
func (h *CourseHandler) AdminListPendingCourses(c *gin.Context) {
	if h.rejectNonAdminJWT(c) {
		return
	}
	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()

	filter := bson.M{
		"track":        "recorded",
		"is_published": false,
	}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cur, err := h.storage.CourseDataDB.Collection("courses").Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to load pending courses"})
		return
	}
	defer cur.Close(ctx)

	var courses []models.Course
	if err := cur.All(ctx, &courses); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to decode pending courses"})
		return
	}
	if courses == nil {
		courses = []models.Course{}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"courses": courses,
	})
}

// AdminPublishCourse grants admin-only access to publish or unpublish a course.
func (h *CourseHandler) AdminPublishCourse(c *gin.Context) {
	if h.rejectNonAdminJWT(c) {
		return
	}
	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	var req struct {
		IsPublished *bool  `json:"is_published"`
		Enabled     *bool  `json:"enabled"`
		Status      string `json:"status"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid request payload"})
		return
	}

	boolPtr := req.IsPublished
	if boolPtr == nil {
		boolPtr = req.Enabled
	}
	isPublished, valid := parseBooleanToggle(boolPtr, req.Status)
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Provide is_published (boolean)"})
		return
	}

	courseParam := strings.TrimSpace(c.Param("id"))
	idOrFilters := []bson.M{{"course_id": courseParam}, {"slug": courseParam}}
	if oid, err := primitive.ObjectIDFromHex(courseParam); err == nil {
		idOrFilters = append(idOrFilters, bson.M{"_id": oid})
	}

	status := "draft"
	if isPublished {
		status = "published"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()

	var targetCourse models.Course
	if err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, bson.M{"$or": idOrFilters}).Decode(&targetCourse); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	updRes, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
		ctx,
		bson.M{"_id": targetCourse.ID},
		bson.M{
			"$set": bson.M{
				"is_published": isPublished,
				"status":       status,
				"updated_at":   time.Now(),
			},
		},
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update publish status"})
		return
	}
	if updRes.MatchedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}
	h.invalidateCourseListCache(ctx)

	// Push notification to the tutor's notification box when Admin approves/publishes the course
	if isPublished && h.storage.Mongo != nil && strings.TrimSpace(targetCourse.Instructor) != "" {
		var tutorUser models.User
		tutorFilter := bson.M{
			"role": "tutor",
			"name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(strings.TrimSpace(targetCourse.Instructor)) + "$", Options: "i"},
		}
		if err := h.storage.Mongo.Collection("users").FindOne(ctx, tutorFilter).Decode(&tutorUser); err == nil {
			tutorUID := strings.TrimSpace(tutorUser.UID)
			if tutorUID == "" && !tutorUser.ID.IsZero() {
				tutorUID = tutorUser.ID.Hex()
			}
			if tutorUID != "" {
				notifDoc := NotificationDoc{
					ID:          primitive.NewObjectID(),
					UserUID:     tutorUID,
					Type:        "course_approved",
					Title:       "Course Approved & Published",
					Message:     fmt.Sprintf("Your course \"%s\" has been approved by Admin and is now published.", targetCourse.Title),
					ReferenceID: targetCourse.CourseID,
					FromName:    "Admin",
					Status:      "published",
					Read:        false,
					CreatedAt:   time.Now(),
				}
				_, _ = h.storage.Mongo.Collection("notifications").InsertOne(ctx, notifDoc)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":      true,
		"is_published": isPublished,
		"status":       status,
	})
}

// AdminDeleteCourse grants admin-only access to remove a course.
func (h *CourseHandler) AdminDeleteCourse(c *gin.Context) {
	if h.rejectNonAdminJWT(c) {
		return
	}
	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	courseParam := strings.TrimSpace(c.Param("id"))
	idOrFilters := []bson.M{{"course_id": courseParam}, {"slug": courseParam}}
	if oid, err := primitive.ObjectIDFromHex(courseParam); err == nil {
		idOrFilters = append(idOrFilters, bson.M{"_id": oid})
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 6*time.Second)
	defer cancel()

	delRes, err := h.storage.CourseDataDB.Collection("courses").DeleteOne(ctx, bson.M{"$or": idOrFilters})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to remove course"})
		return
	}
	if delRes.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}
	h.invalidateCourseListCache(ctx)

	c.JSON(http.StatusOK, gin.H{"success": true})
}
