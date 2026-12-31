package handlers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"courselms/backend/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const maxCourseVideoBytes = 250 << 20 // 250 MB

func (h *CourseHandler) findTutorOwnedCourse(ctx context.Context, tutorName, courseParam string) (*models.Course, error) {
	idOrFilters := []bson.M{{"course_id": courseParam}, {"slug": courseParam}}
	if oid, err := primitive.ObjectIDFromHex(courseParam); err == nil {
		idOrFilters = append(idOrFilters, bson.M{"_id": oid})
	}
	filter := bson.M{
		"track":      "recorded",
		"instructor": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
		"$or":        idOrFilters,
	}
	var course models.Course
	if err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, filter).Decode(&course); err != nil {
		return nil, err
	}
	return &course, nil
}

func effectiveCourseModules(c *models.Course) []models.Module {
	if c == nil {
		return []models.Module{}
	}
	if len(c.Syllabus) > 0 {
		return c.Syllabus
	}
	if len(c.Modules) > 0 {
		return c.Modules
	}
	return []models.Module{}
}

func buildWorkingRevision(c *models.Course) models.CourseRevision {
	if c.PendingRevision != nil {
		rev := *c.PendingRevision
		if rev.Syllabus == nil {
			rev.Syllabus = effectiveCourseModules(c)
		}
		if rev.Features == nil {
			rev.Features = append([]string{}, c.Features...)
		}
		if rev.Title == "" {
			rev.Title = c.Title
		}
		return rev
	}
	return models.CourseRevision{
		Title:         c.Title,
		Subtitle:      c.Subtitle,
		Level:         c.Level,
		DurationHours: c.DurationHours,
		Description:   c.Description,
		Thumbnail:     c.Thumbnail,
		Features:      append([]string{}, c.Features...),
		Syllabus:      append([]models.Module{}, effectiveCourseModules(c)...),
		UpdatedAt:     time.Now(),
	}
}

func countModuleLessons(modules []models.Module) int {
	total := 0
	for _, m := range modules {
		total += len(m.Lessons)
	}
	return total
}

func sanitizeStringSlice(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]bool)
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// GetTutorCourseDetail returns full course setup data (modules, video URLs, custom features, and module resources).
// GET /api/v1/tutor/courses/:id
func (h *CourseHandler) GetTutorCourseDetail(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	if h.storage.CourseDataDB == nil || tutorName == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Course storage unavailable"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	modules := effectiveCourseModules(course)
	editableTitle := course.Title
	editableSubtitle := course.Subtitle
	editableLevel := course.Level
	editableDuration := course.DurationHours
	editableDesc := course.Description
	editableThumb := course.Thumbnail
	editableFeatures := course.Features

	if course.IsPublished && course.PendingRevision != nil {
		rev := course.PendingRevision
		if rev.Title != "" {
			editableTitle = rev.Title
		}
		editableSubtitle = rev.Subtitle
		if rev.Level != "" {
			editableLevel = rev.Level
		}
		if rev.DurationHours > 0 {
			editableDuration = rev.DurationHours
		}
		editableDesc = rev.Description
		editableThumb = rev.Thumbnail
		if rev.Features != nil {
			editableFeatures = rev.Features
		}
		if rev.Syllabus != nil {
			modules = rev.Syllabus
		}
	}

	resources := make([]TutorCourseResource, 0)
	cur, resErr := h.storage.CourseDataDB.Collection("tutor_course_resources").Find(
		ctx,
		bson.M{
			"course_id":  course.CourseID,
			"tutor_name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(tutorName) + "$", Options: "i"},
		},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}),
	)
	if resErr == nil {
		defer cur.Close(ctx)
		_ = cur.All(ctx, &resources)
	}

	c.JSON(http.StatusOK, gin.H{
		"success":              true,
		"tutor_create_enabled": h.getTutorCreateEnabled(ctx),
		"course": gin.H{
			"id":                    course.ID.Hex(),
			"course_id":             course.CourseID,
			"title":                 editableTitle,
			"subtitle":              editableSubtitle,
			"slug":                  course.Slug,
			"level":                 editableLevel,
			"instructor":            course.Instructor,
			"duration_hours":        editableDuration,
			"description":           editableDesc,
			"thumbnail":             editableThumb,
			"features":              editableFeatures,
			"modules":               modules,
			"lessons_count":         countModuleLessons(modules),
			"status":                course.Status,
			"is_published":          course.IsPublished,
			"has_pending_edits":     course.HasPendingEdits,
			"edit_approval_status":  course.EditApprovalStatus,
			"edit_rejection_reason": course.EditRejectionReason,
			"updated_at":            course.UpdatedAt,
		},
		"resources": resources,
	})
}

// CreateTutorCourseDraft creates an initial editable draft course during first-time setup.
// POST /api/v1/tutor/courses/draft
func (h *CourseHandler) CreateTutorCourseDraft(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor course creation is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}
	if h.storage.CourseDataDB == nil || tutorName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Tutor profile unavailable"})
		return
	}

	var req struct {
		Title         string   `json:"title" binding:"required"`
		Subtitle      string   `json:"subtitle"`
		Level         string   `json:"level" binding:"required"`
		DurationHours float64  `json:"duration_hours" binding:"required,gt=0"`
		Description   string   `json:"description"`
		Thumbnail     string   `json:"thumbnail"`
		Features      []string `json:"features"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Level) == "" || req.DurationHours <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Course title, level, and duration are required"})
		return
	}

	slug := slugifyCourseTitle(req.Title)
	courseID := "crs_" + slug
	level := strings.TrimSpace(req.Level)

	now := time.Now()
	courseDoc := models.Course{
		CourseID:      courseID,
		Title:         strings.TrimSpace(req.Title),
		Subtitle:      strings.TrimSpace(req.Subtitle),
		Slug:          slug,
		Track:         "recorded",
		Level:         level,
		Instructor:    tutorName,
		DurationHours: req.DurationHours,
		Status:        "draft",
		Thumbnail:     strings.TrimSpace(req.Thumbnail),
		Description:   strings.TrimSpace(req.Description),
		Features:      sanitizeStringSlice(req.Features),
		Syllabus:      []models.Module{},
		IsPublished:   false,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	res, err := h.storage.CourseDataDB.Collection("courses").InsertOne(ctx, courseDoc)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save draft course"})
		return
	}
	if oid, ok := res.InsertedID.(primitive.ObjectID); ok {
		courseDoc.ID = oid
	}

	c.JSON(http.StatusCreated, gin.H{
		"success":  true,
		"saved_at": now.UTC().Format(time.RFC3339),
		"course": gin.H{
			"id":            courseDoc.ID.Hex(),
			"course_id":     courseDoc.CourseID,
			"title":         courseDoc.Title,
			"subtitle":      courseDoc.Subtitle,
			"slug":          courseDoc.Slug,
			"level":         courseDoc.Level,
			"instructor":    courseDoc.Instructor,
			"duration_hours": courseDoc.DurationHours,
			"description":   courseDoc.Description,
			"thumbnail":     courseDoc.Thumbnail,
			"features":      courseDoc.Features,
			"modules":       courseDoc.Syllabus,
			"status":        courseDoc.Status,
			"is_published":  false,
		},
	})
}

// UpdateTutorCourseMetadata auto-saves customized course details and features.
// First-time drafts save directly; published courses stage edits into pending_revision.
// PUT /api/v1/tutor/courses/:id
func (h *CourseHandler) UpdateTutorCourseMetadata(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor course editing is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	var req struct {
		Title         *string  `json:"title"`
		Subtitle      *string  `json:"subtitle"`
		Level         *string  `json:"level"`
		DurationHours *float64 `json:"duration_hours"`
		Description   *string  `json:"description"`
		Thumbnail     *string  `json:"thumbnail"`
		Features      []string `json:"features"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid update payload"})
		return
	}

	now := time.Now()
	if course.IsPublished {
		rev := buildWorkingRevision(course)
		if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
			rev.Title = strings.TrimSpace(*req.Title)
		}
		if req.Subtitle != nil {
			rev.Subtitle = strings.TrimSpace(*req.Subtitle)
		}
		if req.Level != nil {
			rev.Level = strings.TrimSpace(*req.Level)
		}
		if req.DurationHours != nil {
			rev.DurationHours = *req.DurationHours
		}
		if req.Description != nil {
			rev.Description = strings.TrimSpace(*req.Description)
		}
		if req.Thumbnail != nil {
			rev.Thumbnail = strings.TrimSpace(*req.Thumbnail)
		}
		if req.Features != nil {
			rev.Features = sanitizeStringSlice(req.Features)
		}
		rev.UpdatedAt = now

		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		)
	} else {
		setFields := bson.M{"updated_at": now}
		if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
			setFields["title"] = strings.TrimSpace(*req.Title)
		}
		if req.Subtitle != nil {
			setFields["subtitle"] = strings.TrimSpace(*req.Subtitle)
		}
		if req.Level != nil {
			setFields["level"] = strings.TrimSpace(*req.Level)
		}
		if req.DurationHours != nil {
			setFields["duration_hours"] = *req.DurationHours
		}
		if req.Description != nil {
			setFields["description"] = strings.TrimSpace(*req.Description)
		}
		if req.Thumbnail != nil {
			setFields["thumbnail"] = strings.TrimSpace(*req.Thumbnail)
		}
		if req.Features != nil {
			setFields["features"] = sanitizeStringSlice(req.Features)
		}

		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": setFields},
		)
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save course changes"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":                 true,
		"requires_admin_approval": course.IsPublished,
		"saved_at":                now.UTC().Format(time.RFC3339),
	})
}

// CreateTutorModule appends a new custom module to a tutor-owned course.
// POST /api/v1/tutor/courses/:id/modules
func (h *CourseHandler) CreateTutorModule(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor module creation is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	var req struct {
		Title          string   `json:"title"`
		Description    string   `json:"description"`
		CustomFeatures []string `json:"custom_features"`
	}
	_ = c.ShouldBindJSON(&req)

	title := strings.TrimSpace(req.Title)
	now := time.Now()

	if course.IsPublished {
		rev := buildWorkingRevision(course)
		if title == "" {
			title = fmt.Sprintf("Module %d", len(rev.Syllabus)+1)
		}
		newMod := models.Module{
			ModuleID:       "mod_" + uuid.NewString()[:8],
			Title:          title,
			Description:    strings.TrimSpace(req.Description),
			CustomFeatures: sanitizeStringSlice(req.CustomFeatures),
			Order:          len(rev.Syllabus) + 1,
			Lessons:        []models.Lesson{},
			UpdatedAt:      now,
		}
		rev.Syllabus = append(rev.Syllabus, newMod)
		rev.UpdatedAt = now

		if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to add module"})
			return
		}

		c.JSON(http.StatusCreated, gin.H{
			"success":                 true,
			"requires_admin_approval": true,
			"saved_at":                now.UTC().Format(time.RFC3339),
			"module":                  newMod,
		})
		return
	}

	modules := effectiveCourseModules(course)
	if title == "" {
		title = fmt.Sprintf("Module %d", len(modules)+1)
	}
	newMod := models.Module{
		ModuleID:       "mod_" + uuid.NewString()[:8],
		Title:          title,
		Description:    strings.TrimSpace(req.Description),
		CustomFeatures: sanitizeStringSlice(req.CustomFeatures),
		Order:          len(modules) + 1,
		Lessons:        []models.Lesson{},
		UpdatedAt:      now,
	}
	modules = append(modules, newMod)

	if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
		ctx,
		bson.M{"_id": course.ID},
		bson.M{"$set": bson.M{
			"syllabus":      modules,
			"lessons_count": countModuleLessons(modules),
			"updated_at":    now,
		}},
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to add module"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"success":                 true,
		"requires_admin_approval": false,
		"saved_at":                now.UTC().Format(time.RFC3339),
		"module":                  newMod,
	})
}

// UpdateTutorModule auto-saves a module's custom title, description, custom features, and lessons.
// PUT /api/v1/tutor/courses/:id/modules/:moduleId
func (h *CourseHandler) UpdateTutorModule(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor module editing is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	moduleID := strings.TrimSpace(c.Param("moduleId"))
	var req struct {
		Title          *string         `json:"title"`
		Description    *string         `json:"description"`
		CustomFeatures []string        `json:"custom_features"`
		Lessons        []models.Lesson `json:"lessons"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Invalid module payload"})
		return
	}

	applyModulePatch := func(mods []models.Module, now time.Time) ([]models.Module, *models.Module, bool) {
		for i := range mods {
			if mods[i].ModuleID == moduleID {
				if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
					mods[i].Title = strings.TrimSpace(*req.Title)
				}
				if req.Description != nil {
					mods[i].Description = strings.TrimSpace(*req.Description)
				}
				if req.CustomFeatures != nil {
					mods[i].CustomFeatures = sanitizeStringSlice(req.CustomFeatures)
				}
				if req.Lessons != nil {
					mods[i].Lessons = req.Lessons
				}
				mods[i].UpdatedAt = now
				updated := mods[i]
				return mods, &updated, true
			}
		}
		return mods, nil, false
	}

	now := time.Now()
	if course.IsPublished {
		rev := buildWorkingRevision(course)
		mods, updatedMod, found := applyModulePatch(rev.Syllabus, now)
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
			return
		}
		rev.Syllabus = mods
		rev.UpdatedAt = now

		if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save module changes"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"success":                 true,
			"requires_admin_approval": true,
			"saved_at":                now.UTC().Format(time.RFC3339),
			"module":                  updatedMod,
		})
		return
	}

	mods, updatedMod, found := applyModulePatch(effectiveCourseModules(course), now)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
		return
	}

	if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
		ctx,
		bson.M{"_id": course.ID},
		bson.M{"$set": bson.M{
			"syllabus":      mods,
			"lessons_count": countModuleLessons(mods),
			"updated_at":    now,
		}},
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to save module changes"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":                 true,
		"requires_admin_approval": false,
		"saved_at":                now.UTC().Format(time.RFC3339),
		"module":                  updatedMod,
	})
}

// DeleteTutorModule deletes a module from a course draft (or staged revision).
// DELETE /api/v1/tutor/courses/:id/modules/:moduleId
func (h *CourseHandler) DeleteTutorModule(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor module editing is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}
	moduleID := strings.TrimSpace(c.Param("moduleId"))

	removeMod := func(mods []models.Module) ([]models.Module, bool) {
		out := make([]models.Module, 0, len(mods))
		removed := false
		for _, m := range mods {
			if m.ModuleID == moduleID {
				removed = true
				continue
			}
			m.Order = len(out) + 1
			out = append(out, m)
		}
		return out, removed
	}

	now := time.Now()
	if course.IsPublished {
		rev := buildWorkingRevision(course)
		nextMods, removed := removeMod(rev.Syllabus)
		if !removed {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
			return
		}
		rev.Syllabus = nextMods
		rev.UpdatedAt = now
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		)
	} else {
		nextMods, removed := removeMod(effectiveCourseModules(course))
		if !removed {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
			return
		}
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"syllabus":      nextMods,
				"lessons_count": countModuleLessons(nextMods),
				"updated_at":    now,
			}},
		)
		_, _ = h.storage.CourseDataDB.Collection("tutor_course_resources").DeleteMany(
			ctx,
			bson.M{"course_id": course.CourseID, "module_id": moduleID},
		)
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to delete module"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"saved_at": now.UTC().Format(time.RFC3339),
	})
}

// UploadTutorModuleVideo uploads a video file to external media storage (Cloudflare)
// and persists the resulting video_url onto the lesson inside CourseDataDB.
// POST /api/v1/tutor/courses/:id/modules/:moduleId/video
func (h *CourseHandler) UploadTutorModuleVideo(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Video upload is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}
	moduleID := strings.TrimSpace(c.Param("moduleId"))

	fileHeader, err := c.FormFile("video")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Please select a video file to upload"})
		return
	}
	if fileHeader.Size <= 0 || fileHeader.Size > maxCourseVideoBytes {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Video size must be between 1 byte and 250 MB"})
		return
	}

	ext := strings.ToLower(filepath.Ext(fileHeader.Filename))
	switch ext {
	case ".mp4", ".webm", ".mov", ".m4v", ".mkv":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Supported video formats: MP4, WebM, MOV, MKV"})
		return
	}

	f, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Failed to read uploaded video"})
		return
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxCourseVideoBytes+1))
	if err != nil || len(data) > maxCourseVideoBytes {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "Failed to read video file or file too large"})
		return
	}

	if h.storage == nil || h.storage.CloudflareVideo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Video upload storage unavailable"})
		return
	}

	lessonTitle := strings.TrimSpace(c.PostForm("lesson_title"))
	if lessonTitle == "" {
		lessonTitle = strings.TrimSuffix(fileHeader.Filename, ext)
	}
	lessonID := strings.TrimSpace(c.PostForm("lesson_id"))
	if lessonID == "" {
		lessonID = "les_" + uuid.NewString()[:8]
	}

	objectKey := fmt.Sprintf("courses/%s/%s/%s%s", course.CourseID, moduleID, lessonID, ext)
	contentType := fileHeader.Header.Get("Content-Type")
	videoURL, storageKey, err := h.storage.CloudflareVideo.UploadVideo(ctx, objectKey, contentType, data)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"success": false, "error": "Failed to store video file"})
		return
	}

	newLesson := models.Lesson{
		LessonID:        lessonID,
		Title:           lessonTitle,
		VideoURL:        videoURL,
		VideoStorageKey: storageKey,
		IsFreeTrial:     strings.EqualFold(c.PostForm("is_free_trial"), "true"),
	}

	upsertLessonInModule := func(mods []models.Module, now time.Time) ([]models.Module, bool) {
		for i := range mods {
			if mods[i].ModuleID == moduleID {
				replaced := false
				for j := range mods[i].Lessons {
					if mods[i].Lessons[j].LessonID == lessonID {
						mods[i].Lessons[j] = newLesson
						replaced = true
						break
					}
				}
				if !replaced {
					mods[i].Lessons = append(mods[i].Lessons, newLesson)
				}
				mods[i].UpdatedAt = now
				return mods, true
			}
		}
		return mods, false
	}

	now := time.Now()
	if course.IsPublished {
		rev := buildWorkingRevision(course)
		mods, found := upsertLessonInModule(rev.Syllabus, now)
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
			return
		}
		rev.Syllabus = mods
		rev.UpdatedAt = now
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		)
	} else {
		mods, found := upsertLessonInModule(effectiveCourseModules(course), now)
		if !found {
			c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Module not found"})
			return
		}
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"syllabus":      mods,
				"lessons_count": countModuleLessons(mods),
				"updated_at":    now,
			}},
		)
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to attach video to module"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":                 true,
		"video_url":               videoURL,
		"lesson":                  newLesson,
		"requires_admin_approval": course.IsPublished,
		"saved_at":                now.UTC().Format(time.RFC3339),
	})
}

// SubmitTutorCourseForApproval submits a draft course (or staged revision on a published course) for Admin approval.
// POST /api/v1/tutor/courses/:id/submit
func (h *CourseHandler) SubmitTutorCourseForApproval(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if !h.getTutorCreateEnabled(ctx) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Course submission is currently disabled by admin."})
		return
	}

	tutorName, ok := h.resolveTutorIdentity(ctx, c)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "Tutor access required"})
		return
	}

	course, err := h.findTutorOwnedCourse(ctx, tutorName, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	now := time.Now()
	if course.IsPublished {
		rev := buildWorkingRevision(course)
		rev.SubmittedAt = now
		rev.UpdatedAt = now
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"pending_revision":      rev,
				"has_pending_edits":     true,
				"edit_approval_status":  "pending_edit_approval",
				"edit_rejection_reason": "",
				"updated_at":            now,
			}},
		)
	} else {
		_, err = h.storage.CourseDataDB.Collection("courses").UpdateOne(
			ctx,
			bson.M{"_id": course.ID},
			bson.M{"$set": bson.M{
				"status":       "pending_approval",
				"is_published": false,
				"updated_at":   now,
			}},
		)
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to submit course"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":      true,
		"is_published": course.IsPublished,
		"status":       map[bool]string{true: "published", false: "pending_approval"}[course.IsPublished],
		"message":      map[bool]string{true: "Course edits submitted for Admin approval.", false: "Course submitted for Admin approval."}[course.IsPublished],
	})
}

func (h *CourseHandler) pushTutorCourseNotification(ctx context.Context, tutorInstructor, title, message, courseID, status string) {
	if h.storage == nil || h.storage.Mongo == nil || strings.TrimSpace(tutorInstructor) == "" {
		return
	}
	var tutorUser models.User
	tutorFilter := bson.M{
		"role": "tutor",
		"name": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(strings.TrimSpace(tutorInstructor)) + "$", Options: "i"},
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
				Title:       title,
				Message:     message,
				ReferenceID: courseID,
				FromName:    "Admin",
				Status:      status,
				Read:        false,
				CreatedAt:   time.Now(),
			}
			_, _ = h.storage.Mongo.Collection("notifications").InsertOne(ctx, notifDoc)
		}
	}
}

// AdminApproveCourseEdits merges staged pending_revision edits into a live published course and notifies the tutor.
// POST /api/v1/admin/courses/:id/approve-edits
func (h *CourseHandler) AdminApproveCourseEdits(c *gin.Context) {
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

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var course models.Course
	if err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, bson.M{"$or": idOrFilters}).Decode(&course); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	now := time.Now()
	setFields := bson.M{
		"has_pending_edits":     false,
		"edit_approval_status":  "approved",
		"edit_rejection_reason": "",
		"updated_at":            now,
	}
	if course.PendingRevision != nil {
		rev := course.PendingRevision
		if rev.Title != "" {
			setFields["title"] = rev.Title
		}
		setFields["subtitle"] = rev.Subtitle
		if rev.Level != "" {
			setFields["level"] = rev.Level
		}
		if rev.DurationHours > 0 {
			setFields["duration_hours"] = rev.DurationHours
		}
		setFields["description"] = rev.Description
		setFields["thumbnail"] = rev.Thumbnail
		if rev.Features != nil {
			setFields["features"] = rev.Features
		}
		if rev.Syllabus != nil {
			setFields["syllabus"] = rev.Syllabus
			setFields["lessons_count"] = countModuleLessons(rev.Syllabus)
		}
	}

	if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
		ctx,
		bson.M{"_id": course.ID},
		bson.M{
			"$set":   setFields,
			"$unset": bson.M{"pending_revision": ""},
		},
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to approve course edits"})
		return
	}

	_, _ = h.storage.CourseDataDB.Collection("tutor_course_resources").UpdateMany(
		ctx,
		bson.M{"course_id": course.CourseID, "approval_status": "pending_edit_approval"},
		bson.M{"$set": bson.M{"approval_status": "active", "updated_at": now}},
	)

	h.invalidateCourseListCache(ctx)
	h.pushTutorCourseNotification(
		ctx,
		course.Instructor,
		"Course Edits Approved",
		fmt.Sprintf("Your edits to \"%s\" have been approved by Admin and are now live.", course.Title),
		course.CourseID,
		"published",
	)

	c.JSON(http.StatusOK, gin.H{"success": true, "edit_approval_status": "approved"})
}

// AdminRejectCourseEdits rejects staged edits on a published course and notifies the tutor.
// POST /api/v1/admin/courses/:id/reject-edits
func (h *CourseHandler) AdminRejectCourseEdits(c *gin.Context) {
	if h.rejectNonAdminJWT(c) {
		return
	}
	if h.storage.CourseDataDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "Database unavailable"})
		return
	}

	var req struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)

	courseParam := strings.TrimSpace(c.Param("id"))
	idOrFilters := []bson.M{{"course_id": courseParam}, {"slug": courseParam}}
	if oid, err := primitive.ObjectIDFromHex(courseParam); err == nil {
		idOrFilters = append(idOrFilters, bson.M{"_id": oid})
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	var course models.Course
	if err := h.storage.CourseDataDB.Collection("courses").FindOne(ctx, bson.M{"$or": idOrFilters}).Decode(&course); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "Course not found"})
		return
	}

	now := time.Now()
	if _, err := h.storage.CourseDataDB.Collection("courses").UpdateOne(
		ctx,
		bson.M{"_id": course.ID},
		bson.M{"$set": bson.M{
			"has_pending_edits":     false,
			"edit_approval_status":  "rejected",
			"edit_rejection_reason": strings.TrimSpace(req.Reason),
			"updated_at":            now,
		}},
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "error": "Failed to update edit status"})
		return
	}

	msg := fmt.Sprintf("Your requested edits to \"%s\" require revision.", course.Title)
	if strings.TrimSpace(req.Reason) != "" {
		msg = fmt.Sprintf("Your edits to \"%s\" were declined: %s", course.Title, strings.TrimSpace(req.Reason))
	}
	h.pushTutorCourseNotification(ctx, course.Instructor, "Course Edits Declined", msg, course.CourseID, "rejected")

	c.JSON(http.StatusOK, gin.H{"success": true, "edit_approval_status": "rejected"})
}

// ServeLocalMediaVideo serves locally staged videos when running in local dev without external bucket config.
// GET /api/v1/media/videos/:filename
func (h *CourseHandler) ServeLocalMediaVideo(c *gin.Context) {
	filename := filepath.Base(strings.TrimSpace(c.Param("filename")))
	if filename == "" || filename == "." || filename == ".." {
		c.Status(http.StatusBadRequest)
		return
	}
	c.File(filepath.Join("uploads", "videos", filename))
}
