package reports

import (
	"context"
	"fmt"
	"log"
	"net/smtp"
	"strings"
	"time"

	"courselms/backend/internal/config"
	"courselms/backend/internal/database"
	"courselms/backend/internal/models"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type AssessmentScoreItem struct {
	Title string  `json:"title" bson:"title"`
	Score float64 `json:"score" bson:"score"`
}

type WeeklyReportDoc struct {
	ID               primitive.ObjectID    `json:"id" bson:"_id,omitempty"`
	StudentUID       string                `json:"student_uid" bson:"student_uid"`
	StudentName      string                `json:"student_name" bson:"student_name"`
	StudentEmail     string                `json:"student_email,omitempty" bson:"student_email,omitempty"`
	StudentAge       int                   `json:"student_age,omitempty" bson:"student_age,omitempty"`
	Target           string                `json:"target" bson:"target"` // parent_dashboard | user_email
	ParentUID        string                `json:"parent_uid,omitempty" bson:"parent_uid,omitempty"`
	WeekStart        string                `json:"week_start" bson:"week_start"`
	WeekEnd          string                `json:"week_end" bson:"week_end"`
	ProgressPercent  float64               `json:"progress_percent" bson:"progress_percent"`
	LessonsCompleted int                   `json:"lessons_completed" bson:"lessons_completed"`
	StreakDays       int                   `json:"streak_days" bson:"streak_days"`
	AverageScore     float64               `json:"average_score" bson:"average_score"`
	Assessments      []AssessmentScoreItem `json:"assessments" bson:"assessments"`
	DeliveryStatus   string                `json:"delivery_status" bson:"delivery_status"`
	CreatedAt        time.Time             `json:"created_at" bson:"created_at"`
}

type DispatchSummary struct {
	TotalProcessed  int `json:"total_processed"`
	ParentDashboard int `json:"parent_dashboard_delivered"`
	UserEmailSent   int `json:"user_email_sent"`
	SkippedNoParent int `json:"skipped_no_parent"`
}

type WeeklyReportService struct {
	storage *database.Storage
	cfg     *config.Config
	stopCh  chan struct{}
}

func NewWeeklyReportService(storage *database.Storage, cfg *config.Config) *WeeklyReportService {
	s := &WeeklyReportService{
		storage: storage,
		cfg:     cfg,
		stopCh:  make(chan struct{}),
	}
	s.ensureIndexes()
	return s
}

func (s *WeeklyReportService) ensureIndexes() {
	if s.storage == nil || s.storage.Mongo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.storage.Mongo.Collection("weekly_reports").Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "parent_uid", Value: 1}, {Key: "student_uid", Value: 1}, {Key: "created_at", Value: -1}}},
		{Keys: bson.D{{Key: "student_uid", Value: 1}, {Key: "created_at", Value: -1}}},
	})
}

func (s *WeeklyReportService) StartScheduler() {
	hours := 168
	if s.cfg != nil && s.cfg.WeeklyReportIntervalHours > 0 {
		hours = s.cfg.WeeklyReportIntervalHours
	}
	ticker := time.NewTicker(time.Duration(hours) * time.Hour)
	log.Printf("[WeeklyReports] Scheduler active (interval: %dh)", hours)

	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				summary, err := s.GenerateAndDispatchAll(ctx)
				cancel()
				if err != nil {
					log.Printf("[WeeklyReports] Scheduled run error: %v", err)
				} else {
					log.Printf("[WeeklyReports] Scheduled run complete: %+v", summary)
				}
			case <-s.stopCh:
				log.Println("[WeeklyReports] Scheduler stopped.")
				return
			}
		}
	}()
}

func (s *WeeklyReportService) Stop() {
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
}

func (s *WeeklyReportService) collectStudentMetrics(ctx context.Context, studentUID string) (float64, int, int, float64, []AssessmentScoreItem) {
	assessments := make([]AssessmentScoreItem, 0)
	var avgScore float64
	var progressPercent float64
	var lessonsCompleted int
	var streakDays int

	if s.storage.LeaderDB != nil {
		var lb struct {
			CourseTitle          string  `bson:"course_title"`
			AssessmentScore      float64 `bson:"assessment_score"`
			AssessmentsCompleted int     `bson:"assessments_completed"`
			StreakDays           int     `bson:"streak_days"`
			LessonsCompleted     int     `bson:"lessons_completed"`
		}
		if err := s.storage.LeaderDB.Collection("leaderboard").FindOne(ctx, bson.M{"uid": studentUID}).Decode(&lb); err == nil {
			avgScore = lb.AssessmentScore
			lessonsCompleted = lb.LessonsCompleted
			if lessonsCompleted == 0 {
				lessonsCompleted = lb.AssessmentsCompleted
			}
			streakDays = lb.StreakDays
			if lb.CourseTitle != "" {
				assessments = append(assessments, AssessmentScoreItem{
					Title: lb.CourseTitle,
					Score: lb.AssessmentScore,
				})
			}
		}
	}

	return progressPercent, lessonsCompleted, streakDays, avgScore, assessments
}

func (s *WeeklyReportService) sendEmailReport(toEmail string, report WeeklyReportDoc) error {
	if s.cfg == nil || strings.TrimSpace(s.cfg.SMTPHost) == "" {
		log.Printf("[WeeklyReports] SMTP_HOST not configured; logged weekly email report for %s (avgScore=%.1f%%)", toEmail, report.AverageScore)
		return fmt.Errorf("smtp_not_configured")
	}

	from := s.cfg.SMTPFrom
	if from == "" {
		from = s.cfg.SMTPUser
	}

	var scoreLines []string
	for _, a := range report.Assessments {
		scoreLines = append(scoreLines, fmt.Sprintf("- %s: %.1f%%", a.Title, a.Score))
	}
	if len(scoreLines) == 0 {
		scoreLines = append(scoreLines, "- No assessments completed this week")
	}

	subject := fmt.Sprintf("Weekly Learning Report (%s to %s)", report.WeekStart, report.WeekEnd)
	body := fmt.Sprintf(
		"Hello %s,\r\n\r\nHere is your weekly progress report (%s to %s):\r\n"+
			"- Course Progress: %.1f%%\r\n"+
			"- Lessons Completed: %d\r\n"+
			"- Study Streak: %d days\r\n"+
			"- Average Assessment Score: %.1f%%\r\n\r\n"+
			"Assessment Scores:\r\n%s\r\n\r\nKeep up the great work!\r\nCourseLMS",
		report.StudentName,
		report.WeekStart,
		report.WeekEnd,
		report.ProgressPercent,
		report.LessonsCompleted,
		report.StreakDays,
		report.AverageScore,
		strings.Join(scoreLines, "\r\n"),
	)

	msg := []byte(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=\"UTF-8\"\r\n\r\n%s",
		from, toEmail, subject, body))

	addr := fmt.Sprintf("%s:%s", s.cfg.SMTPHost, s.cfg.SMTPPort)
	var auth smtp.Auth
	if s.cfg.SMTPUser != "" && s.cfg.SMTPPass != "" {
		auth = smtp.PlainAuth("", s.cfg.SMTPUser, s.cfg.SMTPPass, s.cfg.SMTPHost)
	}
	return smtp.SendMail(addr, auth, from, []string{toEmail}, msg)
}

func (s *WeeklyReportService) GenerateAndDispatchAll(ctx context.Context) (DispatchSummary, error) {
	var summary DispatchSummary
	if s.storage == nil || s.storage.Mongo == nil {
		return summary, fmt.Errorf("primary mongodb unavailable")
	}

	now := time.Now().UTC()
	weekEnd := now.Format("2006-01-02")
	weekStart := now.AddDate(0, 0, -7).Format("2006-01-02")

	cursor, err := s.storage.Mongo.Collection("users").Find(
		ctx,
		bson.M{"role": "recorded", "status": "active"},
		options.Find().SetLimit(500),
	)
	if err != nil {
		return summary, err
	}
	defer cursor.Close(ctx)

	reportsColl := s.storage.Mongo.Collection("weekly_reports")
	linksColl := s.storage.Mongo.Collection("parent_child_links")

	for cursor.Next(ctx) {
		var user models.User
		if err := cursor.Decode(&user); err != nil {
			continue
		}
		studentUID := user.ID.Hex()
		studentName := strings.TrimSpace(user.Name)
		if studentName == "" {
			studentName = "Learner"
		}

		progressPct, lessonsDone, streakDays, avgScore, assessments := s.collectStudentMetrics(ctx, studentUID)

		doc := WeeklyReportDoc{
			ID:               primitive.NewObjectID(),
			StudentUID:       studentUID,
			StudentName:      studentName,
			StudentEmail:     user.Email,
			StudentAge:       user.Age,
			WeekStart:        weekStart,
			WeekEnd:          weekEnd,
			ProgressPercent:  progressPct,
			LessonsCompleted: lessonsDone,
			StreakDays:       streakDays,
			AverageScore:     avgScore,
			Assessments:      assessments,
			CreatedAt:        now,
		}

		// Age-based routing rule:
		// If user <= 18 -> send report to linked Parent Dashboard
		// Else -> send report to user's email
		if user.Age > 0 && user.Age <= 18 {
			doc.Target = "parent_dashboard"
			var link struct {
				ParentUID string `bson:"parent_uid"`
			}
			err := linksColl.FindOne(ctx, bson.M{
				"student_uid": studentUID,
				"status":      "verified",
			}).Decode(&link)
			if err != nil || link.ParentUID == "" {
				doc.DeliveryStatus = "skipped_no_parent"
				summary.SkippedNoParent++
			} else {
				doc.ParentUID = link.ParentUID
				doc.DeliveryStatus = "delivered"
				summary.ParentDashboard++
			}
		} else {
			doc.Target = "user_email"
			if err := s.sendEmailReport(user.Email, doc); err != nil {
				if err.Error() == "smtp_not_configured" {
					doc.DeliveryStatus = "queued_no_smtp"
				} else {
					doc.DeliveryStatus = "failed"
				}
			} else {
				doc.DeliveryStatus = "sent"
				summary.UserEmailSent++
			}
		}

		_, _ = reportsColl.InsertOne(ctx, doc)
		summary.TotalProcessed++
	}

	return summary, nil
}
