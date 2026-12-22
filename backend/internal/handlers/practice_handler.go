package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"courselms/backend/internal/database"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	dailyQuestionsColl   = "daily_streak_questions"
	dailySubmissionsColl = "daily_streak_submissions"
)

type PracticeHandler struct {
	storage *database.Storage
}

func NewPracticeHandler(storage *database.Storage) *PracticeHandler {
	h := &PracticeHandler{storage: storage}
	h.ensureIndexes()
	return h
}

type DailyQuestionOption struct {
	ID        string `json:"id" bson:"id"`
	Text      string `json:"text" bson:"text"`
	Sub       string `json:"sub,omitempty" bson:"sub,omitempty"`
	IsCorrect bool   `json:"isCorrect" bson:"is_correct"`
}

type DailyStreakQuestion struct {
	ID          primitive.ObjectID    `json:"-" bson:"_id,omitempty"`
	QuestionID  string                `json:"id" bson:"question_id"`
	Day         int                   `json:"day,omitempty" bson:"day,omitempty"`
	Month       int                   `json:"month,omitempty" bson:"month,omitempty"`
	Year        int                   `json:"year,omitempty" bson:"year,omitempty"`
	Language    string                `json:"language,omitempty" bson:"language,omitempty"`
	Topic       string                `json:"topic" bson:"topic"`
	Sentence    string                `json:"sentence" bson:"sentence"`
	Translation string                `json:"translation,omitempty" bson:"translation,omitempty"`
	Options     []DailyQuestionOption `json:"options" bson:"options"`
	CorrectIdx  int                   `json:"correctIdx" bson:"correct_idx"`
	Explanation string                `json:"explanation" bson:"explanation"`
	CreatedAt   time.Time             `json:"created_at,omitempty" bson:"created_at,omitempty"`
}

type DailyStreakSubmission struct {
	ID               primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID          string             `json:"user_uid" bson:"user_uid"`
	Year             int                `json:"year" bson:"year"`
	Month            int                `json:"month" bson:"month"`
	Day              int                `json:"day" bson:"day"`
	QuestionID       string             `json:"question_id" bson:"question_id"`
	SelectedOptionID string             `json:"selected_option_id" bson:"selected_option_id"`
	IsCorrect        bool               `json:"is_correct" bson:"is_correct"`
	SubmittedAt      time.Time          `json:"submitted_at" bson:"submitted_at"`
}

func (h *PracticeHandler) practiceDB() *mongo.Database {
	if h.storage == nil {
		return nil
	}
	if h.storage.PracticeDB != nil {
		return h.storage.PracticeDB
	}
	return h.storage.Mongo
}

func (h *PracticeHandler) ensureIndexes() {
	db := h.practiceDB()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	_, _ = db.Collection(dailyQuestionsColl).Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "year", Value: 1}, {Key: "month", Value: 1}, {Key: "day", Value: 1}},
			Options: options.Index().SetName("idx_daily_questions_ymd"),
		},
		{
			Keys:    bson.D{{Key: "language", Value: 1}, {Key: "day", Value: 1}},
			Options: options.Index().SetName("idx_daily_questions_lang_day"),
		},
	})

	_, _ = db.Collection(dailySubmissionsColl).Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_uid", Value: 1}, {Key: "year", Value: 1}, {Key: "month", Value: 1}, {Key: "day", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("idx_daily_submissions_user_ymd_unique"),
	})
}

func (h *PracticeHandler) resolveUID(c *gin.Context) (string, bool) {
	uidVal, _ := c.Get("uid")
	uid, _ := uidVal.(string)
	uid = strings.TrimSpace(uid)
	if uid == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Unauthorized"})
		return "", false
	}
	return uid, true
}

func normalizeQuestionFields(q *DailyStreakQuestion) {
	if q.QuestionID == "" && !q.ID.IsZero() {
		q.QuestionID = q.ID.Hex()
	}
	if q.Options == nil {
		q.Options = make([]DailyQuestionOption, 0)
	}
	// Ensure CorrectIdx matches the option marked IsCorrect
	for i, opt := range q.Options {
		if opt.IsCorrect {
			q.CorrectIdx = i
			break
		}
	}
}

// GetDailyStreakQuestions fetches daily streak questions from MongoDB_practice
// and returns today's question, unlocked calendar questions (past + today only),
// and the authenticated user's completed streak days for the current month.
// GET /api/v1/practice/daily-questions
func (h *PracticeHandler) GetDailyStreakQuestions(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	db := h.practiceDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Practice database unavailable"})
		return
	}

	now := time.Now()
	year := now.Year()
	month := int(now.Month())
	today := now.Day()
	language := strings.TrimSpace(c.Query("language"))

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	filter := bson.M{
		"$or": []bson.M{
			{"day": bson.M{"$lte": today}},
			{"day": bson.M{"$exists": false}},
			{"day": 0},
		},
	}
	if language != "" {
		filter["$and"] = []bson.M{
			{"$or": []bson.M{
				{"language": bson.M{"$regex": "^" + language + "$", "$options": "i"}},
				{"language": ""},
				{"language": bson.M{"$exists": false}},
			}},
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "day", Value: 1}, {Key: "created_at", Value: 1}}).SetLimit(60)
	cur, err := db.Collection(dailyQuestionsColl).Find(ctx, filter, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to fetch daily streak questions"})
		return
	}
	defer cur.Close(ctx)

	questions := make([]DailyStreakQuestion, 0)
	for cur.Next(ctx) {
		var q DailyStreakQuestion
		if err := cur.Decode(&q); err == nil {
			normalizeQuestionFields(&q)
			questions = append(questions, q)
		}
	}

	// Pick today's question (exact year/month/day match > day match > deterministic rotation)
	var todayQuestion *DailyStreakQuestion
	for i := range questions {
		q := &questions[i]
		if q.Year == year && q.Month == month && q.Day == today {
			todayQuestion = q
			break
		}
	}
	if todayQuestion == nil {
		for i := range questions {
			q := &questions[i]
			if q.Day == today {
				todayQuestion = q
				break
			}
		}
	}
	if todayQuestion == nil && len(questions) > 0 {
		idx := (today - 1) % len(questions)
		todayQuestion = &questions[idx]
	}

	// Load user's completed days & today's submission in current month
	completedDays := make([]int, 0)
	var todaySubmission *DailyStreakSubmission
	subCur, subErr := db.Collection(dailySubmissionsColl).Find(ctx, bson.M{
		"user_uid": uid,
		"year":     year,
		"month":    month,
	})
	if subErr == nil {
		defer subCur.Close(ctx)
		for subCur.Next(ctx) {
			var sub DailyStreakSubmission
			if err := subCur.Decode(&sub); err == nil {
				if sub.IsCorrect {
					completedDays = append(completedDays, sub.Day)
				}
				if sub.Day == today {
					copySub := sub
					todaySubmission = &copySub
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":          true,
		"today":            today,
		"month":            month,
		"year":             year,
		"today_question":   todayQuestion,
		"questions":        questions,
		"completed_days":   completedDays,
		"today_submission": todaySubmission,
	})
}

// SubmitDailyStreakAnswer validates and persists a user's daily streak answer
// in MongoDB_practice (locking upcoming future dates server-side).
// POST /api/v1/practice/daily-questions/submit
func (h *PracticeHandler) SubmitDailyStreakAnswer(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	db := h.practiceDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Practice database unavailable"})
		return
	}

	var req struct {
		Day              int    `json:"day"`
		QuestionID       string `json:"question_id"`
		SelectedOptionID string `json:"selected_option_id"`
		IsCorrect        bool   `json:"is_correct"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid request payload"})
		return
	}

	now := time.Now()
	year := now.Year()
	month := int(now.Month())
	today := now.Day()
	day := req.Day
	if day <= 0 {
		day = today
	}
	if day > today {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": "Upcoming days are locked until that date"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	// Verify correctness from MongoDB_practice when question_id is present
	isCorrect := req.IsCorrect
	if req.QuestionID != "" {
		qFilter := bson.M{"question_id": req.QuestionID}
		if oid, err := primitive.ObjectIDFromHex(req.QuestionID); err == nil {
			qFilter = bson.M{"$or": []bson.M{{"question_id": req.QuestionID}, {"_id": oid}}}
		}
		var q DailyStreakQuestion
		if err := db.Collection(dailyQuestionsColl).FindOne(ctx, qFilter).Decode(&q); err == nil {
			isCorrect = false
			for _, opt := range q.Options {
				if opt.ID == req.SelectedOptionID && opt.IsCorrect {
					isCorrect = true
					break
				}
			}
		}
	}

	sub := DailyStreakSubmission{
		UserUID:          uid,
		Year:             year,
		Month:            month,
		Day:              day,
		QuestionID:       req.QuestionID,
		SelectedOptionID: req.SelectedOptionID,
		IsCorrect:        isCorrect,
		SubmittedAt:      now.UTC(),
	}

	_, err := db.Collection(dailySubmissionsColl).UpdateOne(
		ctx,
		bson.M{"user_uid": uid, "year": year, "month": month, "day": day},
		bson.M{"$set": sub},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save streak submission"})
		return
	}

	completedDays := make([]int, 0)
	cur, err := db.Collection(dailySubmissionsColl).Find(ctx, bson.M{
		"user_uid":   uid,
		"year":       year,
		"month":      month,
		"is_correct": true,
	})
	if err == nil {
		defer cur.Close(ctx)
		for cur.Next(ctx) {
			var s DailyStreakSubmission
			if cur.Decode(&s) == nil {
				completedDays = append(completedDays, s.Day)
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success":        true,
		"is_correct":     isCorrect,
		"completed_days": completedDays,
	})
}

const dailyTasksColl = "daily_tasks"

type DailyTaskDoc struct {
	ID          primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	UserUID     string             `json:"user_uid" bson:"user_uid"`
	Title       string             `json:"title" bson:"title"`
	Subtitle    string             `json:"subtitle" bson:"subtitle"`
	StatusColor string             `json:"statusColor" bson:"status_color"`
	CreatedAt   time.Time          `json:"created_at" bson:"created_at"`
}

func (h *PracticeHandler) tasksDB() *mongo.Database {
	if h.storage != nil && h.storage.Mongo != nil {
		return h.storage.Mongo
	}
	return h.practiceDB()
}

// GetTasks returns the user's active Today's Checklist tasks.
// GET /api/v1/tasks
func (h *PracticeHandler) GetTasks(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	db := h.tasksDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(50)
	cur, err := db.Collection(dailyTasksColl).Find(ctx, bson.M{"user_uid": uid}, opts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to load tasks"})
		return
	}
	defer cur.Close(ctx)

	tasks := make([]DailyTaskDoc, 0)
	for cur.Next(ctx) {
		var t DailyTaskDoc
		if cur.Decode(&t) == nil {
			tasks = append(tasks, t)
		}
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "tasks": tasks})
}

// CreateTask adds a new task to Today's Checklist in MongoDB.
// POST /api/v1/tasks
func (h *PracticeHandler) CreateTask(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	db := h.tasksDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	var req struct {
		Title    string `json:"title"`
		Subtitle string `json:"subtitle"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Title) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "title is required"})
		return
	}

	subtitle := strings.TrimSpace(req.Subtitle)
	if subtitle == "" {
		subtitle = "Today's Goal"
	}

	doc := DailyTaskDoc{
		ID:          primitive.NewObjectID(),
		UserUID:     uid,
		Title:       strings.TrimSpace(req.Title),
		Subtitle:    subtitle,
		StatusColor: "text-primary",
		CreatedAt:   time.Now().UTC(),
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	if _, err := db.Collection(dailyTasksColl).InsertOne(ctx, doc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Failed to save task"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"success": true, "task": doc})
}

// CompleteTask removes a task from the backend once marked completed.
// POST /api/v1/tasks/:id/complete or DELETE /api/v1/tasks/:id
func (h *PracticeHandler) CompleteTask(c *gin.Context) {
	uid, ok := h.resolveUID(c)
	if !ok {
		return
	}
	db := h.tasksDB()
	if db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Database unavailable"})
		return
	}

	taskID, err := primitive.ObjectIDFromHex(strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid task ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()

	res, err := db.Collection(dailyTasksColl).DeleteOne(ctx, bson.M{
		"_id":      taskID,
		"user_uid": uid,
	})
	if err != nil || res.DeletedCount == 0 {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Task not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true})
}
