package handlers

import (
	"context"
	"net/http"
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

type ParentHandler struct {
	storage *database.Storage
}

func NewParentHandler(storage *database.Storage) *ParentHandler {
	h := &ParentHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type ParentChildLink struct {
	ID           primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	ParentUID    string             `json:"parent_uid" bson:"parent_uid"`
	ParentEmail  string             `json:"parent_email,omitempty" bson:"parent_email,omitempty"`
	StudentUID   string             `json:"student_uid" bson:"student_uid"`
	StudentEmail string             `json:"student_email,omitempty" bson:"student_email,omitempty"`
	StudentName  string             `json:"student_name" bson:"student_name"`
	Relationship string             `json:"relationship,omitempty" bson:"relationship,omitempty"`
	Status       string             `json:"status" bson:"status"`
	CreatedAt    time.Time          `json:"created_at" bson:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at" bson:"updated_at"`
}

type VerifiedChildSummary struct {
	ID           string `json:"id"`
	StudentUID   string `json:"student_uid"`
	StudentName  string `json:"student_name"`
	Relationship string `json:"relationship,omitempty"`
	Status       string `json:"status"`
}

func (h *ParentHandler) ensureIndexes() {
	if h.storage == nil || h.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	coll := h.storage.Mongo.Collection("parent_child_links")
	_, _ = coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "parent_uid", Value: 1}, {Key: "student_uid", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetName("idx_parent_student_unique"),
		},
		{
			// Enforce exclusive mapping: once verified, a student_uid cannot be mapped to another parent
			Keys: bson.D{{Key: "student_uid", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetPartialFilterExpression(bson.M{"status": "verified"}).
				SetName("idx_verified_student_exclusive"),
		},
	})
}

func (h *ParentHandler) requireParentAuth(c *gin.Context) (string, string, bool) {
	roleVal, _ := c.Get("userRole")
	role, _ := roleVal.(string)
	if strings.ToLower(strings.TrimSpace(role)) != "parent" {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"message": "Parent account access required",
		})
		return "", "", false
	}

	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	emailVal, _ := c.Get("userEmail")
	email, _ := emailVal.(string)
	if uid == "" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Invalid parent session",
		})
		return "", "", false
	}
	return uid, email, true
}

// GetChildren returns ONLY the verified children mapped exclusively to the logged-in parent.
// GET /api/v1/parent/children
func (h *ParentHandler) GetChildren(c *gin.Context) {
	parentUID, _, ok := h.requireParentAuth(c)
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

	cursor, err := h.storage.Mongo.Collection("parent_child_links").Find(
		ctx,
		bson.M{"parent_uid": parentUID, "status": "verified"},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to fetch mapped children",
		})
		return
	}
	defer cursor.Close(ctx)

	children := make([]VerifiedChildSummary, 0)
	for cursor.Next(ctx) {
		var link ParentChildLink
		if err := cursor.Decode(&link); err != nil {
			continue
		}
		children = append(children, VerifiedChildSummary{
			ID:           link.ID.Hex(),
			StudentUID:   link.StudentUID,
			StudentName:  link.StudentName,
			Relationship: link.Relationship,
			Status:       link.Status,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"children": children,
	})
}

type linkChildRequest struct {
	StudentEmail string `json:"student_email"`
	StudentUID   string `json:"student_uid"`
	Relationship string `json:"relationship"`
}

// RequestChildLink verifies the student exists and is not already mapped to another parent,
// then stores the parent-child link in MongoDB.
// POST /api/v1/parent/link-request
func (h *ParentHandler) RequestChildLink(c *gin.Context) {
	parentUID, parentEmail, ok := h.requireParentAuth(c)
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

	var req linkChildRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Invalid request payload",
		})
		return
	}

	targetEmail := strings.ToLower(strings.TrimSpace(req.StudentEmail))
	targetUID := strings.TrimSpace(req.StudentUID)
	if targetEmail == "" && targetUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "Provide child email or student ID",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// 1. Find student in primary users collection (must be a student/recorded account)
	userFilter := bson.M{"role": "recorded"}
	if targetEmail != "" {
		userFilter["email"] = targetEmail
	} else {
		if oid, err := primitive.ObjectIDFromHex(targetUID); err == nil {
			userFilter["_id"] = oid
		} else {
			c.JSON(http.StatusNotFound, gin.H{
				"success": false,
				"message": "Student account not found",
			})
			return
		}
	}

	var student models.User
	err := h.storage.Mongo.Collection("users").FindOne(ctx, userFilter).Decode(&student)
	if err != nil {
		// Also check leaderboard collection in case student exists there by uid/email
		var lbEntry LeaderboardEntry
		foundInLB := false
		if h.storage.LeaderDB != nil {
			lbFilter := bson.M{}
			if targetEmail != "" {
				lbFilter["email"] = targetEmail
			} else {
				lbFilter["uid"] = targetUID
			}
			if lbErr := h.storage.LeaderDB.Collection("leaderboard").FindOne(ctx, lbFilter).Decode(&lbEntry); lbErr == nil && lbEntry.UID != "" {
				foundInLB = true
			}
		}
		if !foundInLB {
			c.JSON(http.StatusNotFound, gin.H{
				"success": false,
				"message": "Student account not found",
			})
			return
		}
		student.Email = lbEntry.Email
		student.Name = lbEntry.Name
		targetUID = lbEntry.UID
	} else {
		targetUID = student.ID.Hex()
	}

	studentName := strings.TrimSpace(student.Name)
	if studentName == "" {
		studentName = "Student"
	}

	linksColl := h.storage.Mongo.Collection("parent_child_links")

	// 2. Exclusivity check: ensure child is NOT already mapped to any other parent
	var existingLink ParentChildLink
	err = linksColl.FindOne(ctx, bson.M{
		"student_uid": targetUID,
		"status":      "verified",
	}).Decode(&existingLink)

	if err == nil {
		if existingLink.ParentUID == parentUID {
			c.JSON(http.StatusOK, gin.H{
				"success": true,
				"message": "Child is already linked to your account",
				"child": VerifiedChildSummary{
					ID:           existingLink.ID.Hex(),
					StudentUID:   existingLink.StudentUID,
					StudentName:  existingLink.StudentName,
					Relationship: existingLink.Relationship,
					Status:       existingLink.Status,
				},
			})
			return
		}
		// Already mapped to another parent — do NOT expose child name or details
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"message": "This student is already linked to another parent account",
		})
		return
	}

	relationship := strings.TrimSpace(req.Relationship)
	if relationship == "" {
		relationship = "Parent"
	}
	now := time.Now().UTC()

	doc := ParentChildLink{
		ID:           primitive.NewObjectID(),
		ParentUID:    parentUID,
		ParentEmail:  parentEmail,
		StudentUID:   targetUID,
		StudentEmail: student.Email,
		StudentName:  studentName,
		Relationship: relationship,
		Status:       "verified",
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if _, err := linksColl.InsertOne(ctx, doc); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			c.JSON(http.StatusConflict, gin.H{
				"success": false,
				"message": "This student is already linked to another parent account",
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": "Failed to save parent-child mapping",
		})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"success": true,
		"message": "Child linked successfully",
		"child": VerifiedChildSummary{
			ID:           doc.ID.Hex(),
			StudentUID:   doc.StudentUID,
			StudentName:  doc.StudentName,
			Relationship: doc.Relationship,
			Status:       doc.Status,
		},
	})
}

// GetChildProgress returns progress metrics, courses, and assessments ONLY if the child
// is verified and exclusively mapped to the requesting parent.
// GET /api/v1/parent/child-progress?student_uid=...
func (h *ParentHandler) GetChildProgress(c *gin.Context) {
	parentUID, _, ok := h.requireParentAuth(c)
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

	studentUID := strings.TrimSpace(c.Query("student_uid"))
	if studentUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "student_uid is required",
		})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// Verify exclusive mapping belongs to this parent
	var link ParentChildLink
	err := h.storage.Mongo.Collection("parent_child_links").FindOne(ctx, bson.M{
		"parent_uid":  parentUID,
		"student_uid": studentUID,
		"status":      "verified",
	}).Decode(&link)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{
			"success": false,
			"message": "You do not have access to this student's progress",
		})
		return
	}

	// Gather ONLY the child's enrolled courses (from user allocations or leaderboard record)
	courses := make([]gin.H, 0)
	seenTitles := make(map[string]bool)

	var studentUser models.User
	userLookup := bson.M{"uid": studentUID}
	if oid, oidErr := primitive.ObjectIDFromHex(studentUID); oidErr == nil {
		userLookup = bson.M{"$or": []bson.M{{"_id": oid}, {"uid": studentUID}}}
	}
	_ = h.storage.Mongo.Collection("users").FindOne(ctx, userLookup).Decode(&studentUser)

	enrolledTokens := make([]string, 0)
	for _, alloc := range studentUser.Allocations {
		t := strings.TrimSpace(alloc)
		if t != "" && t != "recorded" && t != "batch" && t != "personal" {
			enrolledTokens = append(enrolledTokens, t)
		}
	}

	if h.storage.CourseDataDB != nil && len(enrolledTokens) > 0 {
		courseFilter := bson.M{
			"$or": []bson.M{
				{"course_id": bson.M{"$in": enrolledTokens}},
				{"slug": bson.M{"$in": enrolledTokens}},
				{"title": bson.M{"$in": enrolledTokens}},
			},
		}
		cur, err := h.storage.CourseDataDB.Collection("courses").Find(ctx, courseFilter, options.Find().SetLimit(20))
		if err == nil {
			defer cur.Close(ctx)
			for cur.Next(ctx) {
				var courseDoc bson.M
				if err := cur.Decode(&courseDoc); err == nil {
					title, _ := courseDoc["title"].(string)
					if title != "" && !seenTitles[title] {
						seenTitles[title] = true
						courses = append(courses, gin.H{
							"id":       courseDoc["course_id"],
							"title":    title,
							"progress": 0,
						})
					}
				}
			}
		}
	}

	recentAssessments := make([]gin.H, 0)
	var avgScore float64
	var progressPercent int
	var lessonsCompleted int
	var streakDays int
	if h.storage.LeaderDB != nil {
		var lbEntry LeaderboardEntry
		if err := h.storage.LeaderDB.Collection("leaderboard").FindOne(ctx, bson.M{"uid": studentUID}).Decode(&lbEntry); err == nil {
			avgScore = lbEntry.AssessmentScore
			lessonsCompleted = lbEntry.LessonsCompleted
			if lessonsCompleted == 0 {
				lessonsCompleted = lbEntry.AssessmentsCompleted
			}
			streakDays = lbEntry.StreakDays
			if lbEntry.TotalAssessments > 0 {
				progressPercent = (lbEntry.AssessmentsCompleted * 100) / lbEntry.TotalAssessments
			}
			if lbEntry.CourseTitle != "" {
				if !seenTitles[lbEntry.CourseTitle] {
					seenTitles[lbEntry.CourseTitle] = true
					courses = append(courses, gin.H{
						"id":       lbEntry.UID,
						"title":    lbEntry.CourseTitle,
						"progress": progressPercent,
					})
				}
				recentAssessments = append(recentAssessments, gin.H{
					"id":    lbEntry.UID,
					"title": lbEntry.CourseTitle,
					"score": lbEntry.AssessmentScore,
				})
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"student": VerifiedChildSummary{
			ID:           link.ID.Hex(),
			StudentUID:   link.StudentUID,
			StudentName:  link.StudentName,
			Relationship: link.Relationship,
			Status:       link.Status,
		},
		"metrics": gin.H{
			"progressPercent":  progressPercent,
			"lessonsCompleted": lessonsCompleted,
			"streakDays":       streakDays,
			"averageScore":     avgScore,
			"weeklyHours":      0,
		},
		"courses":           courses,
		"recentAssessments": recentAssessments,
	})
}
