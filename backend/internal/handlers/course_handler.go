package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"courselms/backend/internal/database"
	"courselms/backend/internal/models"
	"courselms/backend/internal/security"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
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
