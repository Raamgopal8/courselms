package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"courselms/backend/internal/audit"
	"courselms/backend/internal/config"
	"courselms/backend/internal/database"
	"courselms/backend/internal/handlers"
	"courselms/backend/internal/middleware"
	"courselms/backend/internal/queue"
	"courselms/backend/internal/reports"

	"github.com/gin-gonic/gin"
)

func main() {
	log.Println("=====================================================")
	log.Println(" Starting Fledge LMS Macroservice Engine (Go)        ")
	log.Println(" Enterprise Auth, Lockout, Queue & Audit Subsystems  ")
	log.Println("=====================================================")

	cfg := config.LoadConfig()

	if cfg.Env == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	// 1. Initialize MongoDB Atlas (Login, CourseData, Progress, Materials, Practice), Redis & Supabase Shared Pooler
	storage, err := database.InitDatabases(
		cfg.MongoDBURL,
		cfg.MongoDBCourseDataURL,
		cfg.MongoDBProgressURL,
		cfg.MongoDBMaterialsURL,
		cfg.MongoDBPracticeURL,
		cfg.MongoDBLeaderURL,
		cfg.MongoDBNotesURL,
		cfg.MongoDBName,
		cfg.RedisAddr,
		cfg.RedisPassword,
		cfg.RedisDB,
		cfg.SupabaseSharedPooler,
	)
	if err != nil {
		log.Fatalf("[Fatal] Failed to initialize databases: %v", err)
	}
	storage.CloudflareVideo = database.NewCloudflareVideoStorage(
		cfg.CloudflareAccountID,
		cfg.CloudflareR2Bucket,
		cfg.CloudflareR2AccessKeyID,
		cfg.CloudflareR2SecretAccessKey,
		cfg.CloudflareR2Endpoint,
		cfg.CloudflarePublicVideoBaseURL,
		cfg.CloudflareStreamAPIToken,
	)

	// 2. Initialize Asynchronous High-Throughput Audit Service (Buffer: 5000 events)
	auditService := audit.NewAuditService(storage, 5000)

	// 3. Initialize System Queue Structure with Lockout & Scalability Workers
	loginQueue := queue.NewLoginQueue(
		storage,
		auditService,
		cfg.LoginQueueWorkers,
		cfg.LoginQueueCapacity,
		cfg.JWTSecret,
		cfg.LoginQueueTimeoutSec,
		cfg.MaxFailedAttempts,
		cfg.LockoutDurationMinutes,
	)

	// 4. Handlers
	authHandler := handlers.NewAuthHandler(loginQueue, storage, auditService, cfg)
	auditHandler := handlers.NewAuditHandler(auditService)
	resourceHandler := handlers.NewResourceHandler(storage)
	courseHandler := handlers.NewCourseHandler(storage, cfg.JWTSecret)
	assessmentHandler := handlers.NewAssessmentHandler(storage)
	leaderboardHandler := handlers.NewLeaderboardHandler(storage)
	notesHandler := handlers.NewNotesHandler(storage)
	parentHandler := handlers.NewParentHandler(storage)
	weeklyReportService := reports.NewWeeklyReportService(storage, cfg)
	weeklyReportService.StartScheduler()
	reportHandler := handlers.NewReportHandler(storage, weeklyReportService)
	friendHandler := handlers.NewFriendHandler(storage)
	progressShareHandler := handlers.NewProgressShareHandler(storage)
	practiceHandler := handlers.NewPracticeHandler(storage)
	chatHandler := handlers.NewChatHandler(storage)
	settingsHandler := handlers.NewSettingsHandler(storage)

	// 5. Gin Router Setup
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(gin.Logger())
	r.Use(middleware.CORSMiddleware(cfg.AllowedOrigin))
	r.Use(middleware.CloudflareSecurity())

	// Health Check
	r.GET("/health", func(c *gin.Context) {
		qStats := loginQueue.GetStats()
		c.JSON(http.StatusOK, gin.H{
			"status":    "healthy",
			"service":   "courselms-macroservice",
			"timestamp": time.Now().UTC().Format(time.RFC3339),
			"database":  "connected",
			"queue":     qStats,
		})
	})

	// API Routes Group
	v1 := r.Group("/api/v1")
	{
		auth := v1.Group("/auth")
		{
			// Public concurrency-queued authentication
			auth.POST("/login", authHandler.Login)
			auth.POST("/forgot-password", authHandler.ForgotPassword)
			auth.POST("/reset-password", authHandler.ResetPassword)
			auth.GET("/queue-status", authHandler.GetQueueStatus)

			// Protected user routes
			auth.GET("/me", middleware.AuthRequired(cfg.JWTSecret), authHandler.GetMe)
			auth.POST("/password/change", middleware.AuthRequired(cfg.JWTSecret), authHandler.ChangePassword)
			auth.POST("/mfa/toggle", middleware.AuthRequired(cfg.JWTSecret), authHandler.ToggleMFA)
		}

		// Protected Enterprise Audit Log Routes
		auditGroup := v1.Group("/audit")
		auditGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			auditGroup.GET("/logs", auditHandler.GetAuditLogs)
			auditGroup.GET("/stats", auditHandler.GetAuditStats)
		}

		// Protected UID-Allocated Resource Routes
		resourceGroup := v1.Group("/resources")
		resourceGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			resourceGroup.GET("/allocated", resourceHandler.GetAllocatedResources)
			resourceGroup.GET("/check/:resourceId", resourceHandler.CheckResourceAccess)
		}

		// Course Catalog & Curriculum Routes (from CourseData cluster)
		coursesGroup := v1.Group("/courses")
		{
			coursesGroup.GET("", courseHandler.ListCourses)
			coursesGroup.GET("/license", courseHandler.GetCourseLicenseAndRoadmap)
			coursesGroup.GET("/unlock-status", courseHandler.GetCourseUnlockStatus)
			coursesGroup.POST("/quiz-grade", courseHandler.SubmitChapterQuizGrade)
			coursesGroup.GET("/:id", courseHandler.GetCourse)
		}

		// Tutor-only Published Courses & Rounded Purchase Counts
		v1.GET("/tutor/create-status", courseHandler.GetTutorCreateStatus)
		v1.POST("/tutor/create-status", courseHandler.SetTutorCreateStatus)
		v1.POST("/admin/tutor/create/status", courseHandler.SetTutorCreateStatus)

		// Admin-only Course Approval, Publish & Removal Routes (fledgemaster)
		v1.GET("/admin/courses/pending", courseHandler.AdminListPendingCourses)
		v1.POST("/admin/courses/:id/publish", courseHandler.AdminPublishCourse)
		v1.POST("/admin/courses/:id/approve-edits", courseHandler.AdminApproveCourseEdits)
		v1.POST("/admin/courses/:id/reject-edits", courseHandler.AdminRejectCourseEdits)
		v1.DELETE("/admin/courses/:id", courseHandler.AdminDeleteCourse)

		v1.GET("/media/videos/:filename", courseHandler.ServeLocalMediaVideo)

		tutorGroup := v1.Group("/tutor")
		tutorGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			tutorGroup.GET("/courses", courseHandler.GetTutorCourses)
			tutorGroup.POST("/courses", courseHandler.CreateTutorCourse)
			tutorGroup.POST("/courses/draft", courseHandler.CreateTutorCourseDraft)
			tutorGroup.GET("/courses/:id", courseHandler.GetTutorCourseDetail)
			tutorGroup.PUT("/courses/:id", courseHandler.UpdateTutorCourseMetadata)
			tutorGroup.POST("/courses/:id/submit", courseHandler.SubmitTutorCourseForApproval)
			tutorGroup.POST("/courses/:id/modules", courseHandler.CreateTutorModule)
			tutorGroup.PUT("/courses/:id/modules/:moduleId", courseHandler.UpdateTutorModule)
			tutorGroup.DELETE("/courses/:id/modules/:moduleId", courseHandler.DeleteTutorModule)
			tutorGroup.POST("/courses/:id/modules/:moduleId/video", courseHandler.UploadTutorModuleVideo)
			tutorGroup.GET("/resources", courseHandler.GetTutorResources)
			tutorGroup.POST("/resources", courseHandler.CreateTutorResource)
			tutorGroup.PUT("/resources/:id", courseHandler.UpdateTutorResource)
			tutorGroup.DELETE("/resources/:id", courseHandler.DeleteTutorResource)
			tutorGroup.GET("/account", settingsHandler.GetTutorAccountInfo)
			tutorGroup.POST("/account", settingsHandler.UpsertTutorAccountInfo)
			tutorGroup.PUT("/account", settingsHandler.UpsertTutorAccountInfo)
			tutorGroup.DELETE("/account", settingsHandler.DeleteTutorAccountInfo)
		}

		// Assessment Attempt & Server Cooldown Timer Routes
		assessmentGroup := v1.Group("/assessments")
		{
			assessmentGroup.GET("/attempt-status", assessmentHandler.GetAttemptStatus)
			assessmentGroup.POST("/start", assessmentHandler.StartAttempt)
		}

		// Leaderboard Routes (from MongoDB Leader cluster)
		leaderboardGroup := v1.Group("/leaderboard")
		{
			leaderboardGroup.GET("", leaderboardHandler.GetLeaderboard)
			leaderboardGroup.GET("/status", leaderboardHandler.GetStatus)
			leaderboardGroup.POST("/status", leaderboardHandler.SetStatus)
			leaderboardGroup.POST("/toggle", leaderboardHandler.SetStatus)
			leaderboardGroup.POST("/sync", leaderboardHandler.SyncScore)
		}

		// Admin (fledgemaster) Leaderboard Visibility Route
		v1.POST("/admin/leaderboard/status", leaderboardHandler.SetStatus)

		// Admin (fledgemaster) User Account Lock Boolean Routes
		v1.GET("/admin/users/lock-status", authHandler.GetUserLockStatuses)
		v1.POST("/admin/users/lock", authHandler.ToggleUserAccountLock)
		v1.POST("/admin/users/:id/lock", authHandler.ToggleUserAccountLock)

		// AI & Tutor Chat Boolean Status & Admin Toggle Routes (fledgemaster)
		v1.GET("/chat/status", chatHandler.GetStatus)
		v1.POST("/chat/ai/status", chatHandler.SetAIChatStatus)
		v1.POST("/chat/tutor/status", chatHandler.SetTutorChatStatus)
		v1.POST("/admin/chat/ai/status", chatHandler.SetAIChatStatus)
		v1.POST("/admin/chat/tutor/status", chatHandler.SetTutorChatStatus)
		v1.POST("/admin/chat/status", chatHandler.SetChatStatus)
		v1.POST("/admin/chat/tutor/:id/reply", chatHandler.ReplyTutorChat)

		chatGroup := v1.Group("/chat")
		chatGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			chatGroup.GET("/messages", chatHandler.GetMessages)
			chatGroup.POST("/ai", chatHandler.PostAIChat)
			chatGroup.POST("/tutor", chatHandler.PostTutorChat)
		}

		// Personal Notes Routes (from MongoDB Notes cluster)
		notesGroup := v1.Group("/notes")
		{
			notesGroup.GET("", notesHandler.GetNotes)
			notesGroup.POST("", notesHandler.SaveNote)
			notesGroup.DELETE("/:id", notesHandler.DeleteNote)
		}

		// Protected Parent-Child Mapping & Progress Routes
		parentGroup := v1.Group("/parent")
		parentGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			parentGroup.GET("/children", parentHandler.GetChildren)
			parentGroup.POST("/link-request", parentHandler.RequestChildLink)
			parentGroup.GET("/child-progress", parentHandler.GetChildProgress)
			parentGroup.GET("/weekly-reports", reportHandler.GetParentWeeklyReports)
		}

		// Weekly Progress & Assessment Report Routes
		reportsGroup := v1.Group("/reports")
		{
			reportsGroup.GET("/weekly", middleware.AuthRequired(cfg.JWTSecret), reportHandler.GetMyWeeklyReports)
			reportsGroup.POST("/weekly/trigger", reportHandler.TriggerWeeklyReports)
		}

		// Protected Friends Search, Requests, Categories & Groups Routes
		friendsGroup := v1.Group("/friends")
		friendsGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			friendsGroup.GET("/search", friendHandler.SearchByEmail)
			friendsGroup.GET("", friendHandler.GetFriends)
			friendsGroup.POST("", friendHandler.AddFriend)
			friendsGroup.POST("/request", friendHandler.AddFriend)
			friendsGroup.POST("/requests/:id/respond", friendHandler.RespondToFriendRequest)
			friendsGroup.PATCH("/:id/category", friendHandler.UpdateFriendCategory)
			friendsGroup.DELETE("/:id", friendHandler.RemoveFriend)
			friendsGroup.GET("/groups", friendHandler.GetGroups)
			friendsGroup.POST("/groups", friendHandler.CreateGroup)
			friendsGroup.DELETE("/groups/:id", friendHandler.DeleteGroup)

			// Progress Sharing with Friends & Groups
			friendsGroup.GET("/progress/preferences", progressShareHandler.GetPreferences)
			friendsGroup.PUT("/progress/preferences", progressShareHandler.UpdatePreferences)
			friendsGroup.POST("/progress/share", progressShareHandler.ShareProgress)
			friendsGroup.GET("/progress/outgoing", progressShareHandler.GetOutgoingShares)
			friendsGroup.GET("/progress/shared-with-me", progressShareHandler.GetSharedWithMe)
			friendsGroup.GET("/progress/:shareId/detail", progressShareHandler.GetShareDetail)
			friendsGroup.PATCH("/progress/:shareId", progressShareHandler.UpdateShare)
			friendsGroup.DELETE("/progress/:shareId", progressShareHandler.RevokeShare)
			friendsGroup.POST("/progress/:shareId/kudos", progressShareHandler.SendKudos)
		}

		// Protected Practice & Daily Streak Questions Routes (MongoDB_practice)
		practiceGroup := v1.Group("/practice")
		practiceGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			practiceGroup.GET("/daily-questions", practiceHandler.GetDailyStreakQuestions)
			practiceGroup.POST("/daily-questions/submit", practiceHandler.SubmitDailyStreakAnswer)
		}

		// Protected Today's Checklist Task Routes
		tasksGroup := v1.Group("/tasks")
		tasksGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			tasksGroup.GET("", practiceHandler.GetTasks)
			tasksGroup.POST("", practiceHandler.CreateTask)
			tasksGroup.POST("/:id/complete", practiceHandler.CompleteTask)
			tasksGroup.DELETE("/:id", practiceHandler.CompleteTask)
		}

		// Protected Notifications Routes
		notifGroup := v1.Group("/notifications")
		notifGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			notifGroup.GET("", friendHandler.GetNotifications)
			notifGroup.POST("/read-all", friendHandler.MarkAllNotificationsRead)
		}

		// Protected User Settings Routes (Video, Study Goals, Alerts)
		settingsGroup := v1.Group("/settings")
		settingsGroup.Use(middleware.AuthRequired(cfg.JWTSecret))
		{
			settingsGroup.GET("", settingsHandler.GetSettings)
			settingsGroup.PUT("", settingsHandler.UpdateSettings)
		}
	}

	serverAddr := ":" + cfg.Port
	srv := &http.Server{
		Addr:         serverAddr,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Printf("[Server] Macroservice listening on http://0.0.0.0%s\n", serverAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[Server] Listen error: %s\n", err)
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("[Server] Shutting down Macroservice server gracefully...")

	// 1. Drain audit logs & stop weekly report scheduler
	auditService.Stop()
	weeklyReportService.Stop()

	// 2. Close Supabase connection pool
	if storage.Supabase != nil {
		storage.Supabase.Close()
	}

	// 3. Shutdown HTTP listener
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("[Server] Server forced shutdown: %v", err)
	}

	log.Println("[Server] Server stopped successfully.")
}
