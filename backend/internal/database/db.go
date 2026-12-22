package database

import (
	"context"
	"log"
	"time"

	"courselms/backend/internal/models"

	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

type Storage struct {
	Mongo          *mongo.Database
	CourseDataDB   *mongo.Database
	CourseProgress *mongo.Database
	MaterialsDB    *mongo.Database
	PracticeDB     *mongo.Database
	LeaderDB       *mongo.Database
	NotesDB        *mongo.Database
	Redis          *redis.Client
	Supabase       *SupabaseStorage
}

func connectOptionalMongoCluster(uri, dbName, label string, fallback *mongo.Database) *mongo.Database {
	if uri == "" {
		return fallback
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := options.Client().
		ApplyURI(uri).
		SetMaxPoolSize(50).
		SetMinPoolSize(5).
		SetMaxConnIdleTime(5 * time.Minute)
	client, err := mongo.Connect(ctx, opts)
	if err != nil {
		log.Printf("[MongoDB Warning] %s connect failed: %v (using fallback)", label, err)
		return fallback
	}
	if err := client.Ping(ctx, nil); err != nil {
		log.Printf("[MongoDB Warning] %s ping failed: %v", label, err)
	} else {
		log.Printf("[MongoDB] Successfully verified active ping to %s cluster (database: %s)", label, dbName)
	}
	return client.Database(dbName)
}

func InitDatabases(mongoURL, courseDataURL, progressURL, materialsURL, practiceURL, leaderURL, notesURL, dbName, redisAddr, redisPass string, redisDB int, supabasePooler string) (*Storage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	log.Printf("[MongoDB] Connecting to MongoDB Atlas...")
	clientOpts := options.Client().ApplyURI(mongoURL)
	mClient, err := mongo.Connect(ctx, clientOpts)
	if err != nil {
		log.Printf("[MongoDB] Error creating client: %v", err)
		return nil, err
	}

	if err := mClient.Ping(ctx, nil); err != nil {
		log.Printf("[MongoDB] Ping failure: %v", err)
		return nil, err
	}
	log.Printf("[MongoDB] Successfully connected to database: %s", dbName)
	db := mClient.Database(dbName)

	// Create enterprise scalable indexes for millions of users
	CreateIndexes(db)

	// Seed users if empty
	SeedDefaultUsers(db)

	// Redis connection (with fallback if Redis server is not running locally)
	var rClient *redis.Client
	rOpts := &redis.Options{
		Addr:     redisAddr,
		Password: redisPass,
		DB:       redisDB,
	}
	tempRedis := redis.NewClient(rOpts)
	rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rCancel()

	if err := tempRedis.Ping(rCtx).Err(); err != nil {
		log.Printf("[Redis] Warning: Redis is not reachable at %s (%v). Running with in-memory cache fallback.", redisAddr, err)
		rClient = nil
	} else {
		log.Printf("[Redis] Successfully connected to Redis at %s", redisAddr)
		rClient = tempRedis
	}

	// Supabase Shared Pooler connection
	var sStorage *SupabaseStorage
	if supabasePooler != "" {
		sub, err := InitSupabasePool(supabasePooler)
		if err != nil {
			log.Printf("[Supabase WARNING] Supabase shared pooler not reached: %v. Fallback available.", err)
		} else {
			sStorage = sub
		}
	}

	// Connect additional multi-cluster MongoDB databases imported from fledgemaster
	courseDataDB := connectOptionalMongoCluster(courseDataURL, dbName, "CourseData", db)
	progressDB := connectOptionalMongoCluster(progressURL, dbName, "CourseProgress", db)
	materialsDB := connectOptionalMongoCluster(materialsURL, dbName, "Materials", db)
	practiceDB := connectOptionalMongoCluster(practiceURL, dbName, "Practice", db)
	leaderDB := connectOptionalMongoCluster(leaderURL, dbName, "Leaderboard", db)
	notesDB := connectOptionalMongoCluster(notesURL, dbName, "Notes", db)

	if courseDataDB != nil {
		SeedCourseLicenses(courseDataDB)
	}

	return &Storage{
		Mongo:          db,
		CourseDataDB:   courseDataDB,
		CourseProgress: progressDB,
		MaterialsDB:    materialsDB,
		PracticeDB:     practiceDB,
		LeaderDB:       leaderDB,
		NotesDB:        notesDB,
		Redis:          rClient,
		Supabase:       sStorage,
	}, nil
}

func CreateIndexes(db *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	usersColl := db.Collection("users")
	auditColl := db.Collection("audit_logs")

	// 1. Unique index on users.email
	_, err := usersColl.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "email", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("idx_users_email_unique"),
	})
	if err != nil {
		log.Printf("[MongoDB Index Warning] users.email index: %v", err)
	}

	// 2. Index on users.status & users.locked_until for quick lockout lookups
	_, _ = usersColl.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "status", Value: 1}, {Key: "locked_until", Value: 1}},
		Options: options.Index().SetName("idx_users_status_locked"),
	})

	// 3. Composite indexes on audit_logs for rapid audit querying
	_, _ = auditColl.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "email", Value: 1}, {Key: "timestamp", Value: -1}},
			Options: options.Index().SetName("idx_audit_email_time"),
		},
		{
			Keys:    bson.D{{Key: "event_type", Value: 1}, {Key: "timestamp", Value: -1}},
			Options: options.Index().SetName("idx_audit_event_time"),
		},
		{
			Keys:    bson.D{{Key: "ip_address", Value: 1}, {Key: "timestamp", Value: -1}},
			Options: options.Index().SetName("idx_audit_ip_time"),
		},
		{
			// 90-day automatic TTL index for regulatory data hygiene
			Keys:    bson.D{{Key: "timestamp", Value: 1}},
			Options: options.Index().SetExpireAfterSeconds(90 * 24 * 3600).SetName("idx_audit_ttl_90d"),
		},
	})

	log.Println("[MongoDB] Enterprise high-throughput indexes verified.")
}

func SeedDefaultUsers(db *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	usersColl := db.Collection("users")

	// Remove legacy batch and personal records from database
	delRes, err := usersColl.DeleteMany(ctx, bson.M{
		"$or": []bson.M{
			{"role": bson.M{"$in": []string{"batch", "personal"}}},
			{"email": bson.M{"$in": []string{"user@gmail.com", "user1@gmail.com"}}},
		},
	})
	if err == nil && delRes.DeletedCount > 0 {
		log.Printf("[MongoDB] Removed %d legacy batch/personal user records", delRes.DeletedCount)
	}

	count, err := usersColl.CountDocuments(ctx, bson.M{})
	if err != nil {
		log.Printf("[MongoDB] Error counting users: %v", err)
		return
	}

	// Ensure parent@gmail.com exists
	var existingParent models.User
	if err := usersColl.FindOne(ctx, bson.M{"email": "parent@gmail.com"}).Decode(&existingParent); err == mongo.ErrNoDocuments {
		if hashed, hashErr := bcrypt.GenerateFromPassword([]byte("parent123"), bcrypt.DefaultCost); hashErr == nil {
			parentDoc := models.User{
				Email:          "parent@gmail.com",
				Password:       string(hashed),
				Role:           "parent",
				Name:           "Parent",
				Status:         "active",
				FailedAttempts: 0,
				CreatedAt:      time.Now(),
				UpdatedAt:      time.Now(),
			}
			if _, insErr := usersColl.InsertOne(ctx, parentDoc); insErr != nil {
				log.Printf("[MongoDB] Failed to seed parent@gmail.com: %v", insErr)
			} else {
				log.Printf("[MongoDB] Seeded user parent@gmail.com (role: parent)")
			}
		}
	}

	if count > 0 {
		log.Printf("[MongoDB] Users collection ready (%d users).", count)
		return
	}

	log.Println("[MongoDB] Seeding initial LMS cohort user accounts...")

	defaultUsers := []struct {
		Email    string
		Password string
		Role     string
		Name     string
	}{
		{Email: "user2@gmail.com", Password: "789", Role: "recorded", Name: "Alex"},
	}

	for _, u := range defaultUsers {
		hashed, err := bcrypt.GenerateFromPassword([]byte(u.Password), bcrypt.DefaultCost)
		if err != nil {
			log.Printf("[MongoDB] Error hashing password for %s: %v", u.Email, err)
			continue
		}

		userDoc := models.User{
			Email:          u.Email,
			Password:       string(hashed),
			Role:           u.Role,
			Name:           u.Name,
			Status:         "active",
			FailedAttempts: 0,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		}

		_, err = usersColl.InsertOne(ctx, userDoc)
		if err != nil {
			log.Printf("[MongoDB] Failed to seed user %s: %v", u.Email, err)
		} else {
			log.Printf("[MongoDB] Seeded user %s (role: %s)", u.Email, u.Role)
		}
	}
}

// SeedCourseLicenses seeds course license, modules, activities, benefits, and locked roadmaps into CourseDataDB
func SeedCourseLicenses(courseDataDB *mongo.Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	coll := courseDataDB.Collection("course_licenses")
	_, _ = coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "track_key", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("idx_course_licenses_track_unique"),
	})

	count, err := coll.CountDocuments(ctx, bson.M{})
	if err != nil || count > 0 {
		return
	}

	licenses := []interface{}{
		bson.M{
			"track_key": "french",
			"label":     "French",
			"flag":      "🇫🇷",
			"purchased": bson.M{
				"title":          "French A2-B1 Self-Paced Masterclass",
				"level":          "CEFR A2-B1",
				"instructor":     "Hannah Weber",
				"lessons_count":  32,
				"duration_hours": 26,
			},
			"modules": []bson.M{
				{"id": "fr-1", "title": "Module 1: Past Tense Foundations & Auxiliaries", "lessons": "8 Lessons • 5.5h", "status": "Completed", "progress": 100},
				{"id": "fr-2", "title": "Module 2: Daily Routine & Reflexive Verbs", "lessons": "8 Lessons • 6.0h", "status": "Completed", "progress": 100},
				{"id": "fr-3", "title": "Module 3: Passé Composé vs. Imparfait Discourse", "lessons": "8 Lessons • 7.5h", "status": "In Progress", "progress": 44},
				{"id": "fr-4", "title": "Module 4: Travel Transit, Etiquette & DELF B1 Prep", "lessons": "8 Lessons • 7.0h", "status": "Up Next", "progress": 0},
			},
			"activities": []bson.M{
				{"icon": "smart_display", "title": "HD Video Lectures", "detail": "32 self-paced French lessons with [FR / EN] dual subtitles"},
				{"icon": "quiz", "title": "Chapter Checkpoint Quizzes", "detail": "70% pass criteria to unlock next curriculum chapter"},
				{"icon": "mic", "title": "Speaking & Liaison Drills", "detail": "Café roleplay & pronunciation feedback exercises"},
				{"icon": "headphones", "title": "Listening & Dictation Labs", "detail": "Native Parisian audio comprehension & transcripts"},
			},
			"benefits": []bson.M{
				{"icon": "all_inclusive", "title": "Lifetime Access", "desc": "Unlimited replays, future French updates, and offline PDF/audio bundles."},
				{"icon": "verified", "title": "DELF B1 Readiness", "desc": "Structured toward official CEFR B1 certification with mock exams."},
				{"icon": "psychology", "title": "AI & Mentor Support", "desc": "Instant grammar explanations and 24h Sensei/tutor doubt resolution."},
				{"icon": "trending_up", "title": "Tracked Mastery", "desc": "Granular watch-time analytics, streak tracking, and skill badges."},
			},
			"roadmap": []bson.M{
				{"level": "CEFR B2", "title": "French B2 Upper-Intermediate Fluency", "lessons": 48, "hours": 40, "modules": []string{"Subjunctive Nuances & Complex Connectors", "News Debates & Editorial Comprehension", "DELF B2 Essay & Oral Defense"}, "requirement": "Locked • Requires B1 Completion or Upgrade"},
				{"level": "CEFR C1", "title": "French C1 Advanced Academic & Business", "lessons": 60, "hours": 52, "modules": []string{"Formal Rhetoric & Literary Analysis", "Executive Presentations & Negotiation", "DALF C1 Synthesis & Listening"}, "requirement": "Locked • Requires B2 Mastery or Upgrade"},
				{"level": "CEFR C2", "title": "French C2 Native-Level Mastery", "lessons": 70, "hours": 64, "modules": []string{"Idiomatic Nuance & Regional Dialects", "Simultaneous Interpretation & Critique", "Full DALF C2 Certification Prep"}, "requirement": "Locked • Requires C1 Mastery or Upgrade"},
			},
		},
		bson.M{
			"track_key": "german",
			"label":     "German",
			"flag":      "🇩🇪",
			"purchased": bson.M{
				"title":          "German A2 Foundation Masterclass",
				"level":          "CEFR A2",
				"instructor":     "Lukas Richter",
				"lessons_count":  30,
				"duration_hours": 25,
			},
			"modules": []bson.M{
				{"id": "de-1", "title": "Module 1: Nominative, Accusative & Dative Cases", "lessons": "8 Lessons • 6.0h", "status": "Completed", "progress": 100},
				{"id": "de-2", "title": "Module 2: Separable Verbs & Perfekt Tense", "lessons": "8 Lessons • 6.5h", "status": "Completed", "progress": 100},
				{"id": "de-3", "title": "Module 3: Subordinate Clauses (weil, dass, obwohl)", "lessons": "7 Lessons • 6.5h", "status": "In Progress", "progress": 50},
				{"id": "de-4", "title": "Module 4: Workplace Dialogues & Goethe A2 Prep", "lessons": "7 Lessons • 6.0h", "status": "Up Next", "progress": 0},
			},
			"activities": []bson.M{
				{"icon": "smart_display", "title": "HD Video Lectures", "detail": "30 self-paced German lessons with [DE / EN] dual subtitles"},
				{"icon": "quiz", "title": "Chapter Checkpoint Quizzes", "detail": "70% pass criteria to unlock next curriculum chapter"},
				{"icon": "mic", "title": "Pronunciation & Umlaut Drills", "detail": "Guided speaking cadence and sentence-order practice"},
				{"icon": "headphones", "title": "Goethe Audio Comprehension", "detail": "Everyday transit, office, and announcement listening labs"},
			},
			"benefits": []bson.M{
				{"icon": "all_inclusive", "title": "Lifetime Access", "desc": "Unlimited replays, future German updates, and offline PDF/audio bundles."},
				{"icon": "verified", "title": "Goethe A2 Readiness", "desc": "Structured toward official Goethe-Zertifikat A2 with mock tests."},
				{"icon": "psychology", "title": "AI & Mentor Support", "desc": "Instant case/gender explanations and 24h instructor feedback."},
				{"icon": "trending_up", "title": "Tracked Mastery", "desc": "Granular watch-time analytics, streak tracking, and skill badges."},
			},
			"roadmap": []bson.M{
				{"level": "CEFR B1", "title": "German B1 Intermediate Bridge", "lessons": 44, "hours": 36, "modules": []string{"Genitive Case & Konjunktiv II", "Relative Clauses & Passive Voice", "Goethe B1 Reading & Speaking Prep"}, "requirement": "Locked • Requires A2 Completion or Upgrade"},
				{"level": "CEFR B2", "title": "German B2 Business & Technical Fluency", "lessons": 56, "hours": 48, "modules": []string{"Nominalization & Academic Syntax", "German Media, Reports & Debates", "Goethe B2 Timed Mock Exams"}, "requirement": "Locked • Requires B1 Mastery or Upgrade"},
				{"level": "CEFR C1", "title": "German C1 Advanced Mastery", "lessons": 64, "hours": 58, "modules": []string{"Complex Idioms & Formal Correspondence", "University & Executive Presentations", "Goethe C1 Certification Prep"}, "requirement": "Locked • Requires B2 Mastery or Upgrade"},
				{"level": "CEFR C2", "title": "German C2 Native-Level Proficiency", "lessons": 72, "hours": 68, "modules": []string{"Literary Critique & Subtle Register Shifts", "Rapid Native Discourse & Nuance", "GDS C2 Certification Prep"}, "requirement": "Locked • Requires C1 Mastery or Upgrade"},
			},
		},
		bson.M{
			"track_key": "japanese",
			"label":     "Japanese",
			"flag":      "🇯🇵",
			"purchased": bson.M{
				"title":          "JLPT N5 Foundation Masterclass",
				"level":          "JLPT N5",
				"instructor":     "Kenji Takahashi",
				"lessons_count":  32,
				"duration_hours": 24,
			},
			"modules": []bson.M{
				{"id": "jp-1", "title": "Module 1: Hiragana, Katakana & Pronunciation", "lessons": "8 Lessons • 4.5h", "status": "Completed", "progress": 100},
				{"id": "jp-2", "title": "Module 2: Core Particles (は, が, を, に, で)", "lessons": "8 Lessons • 5.5h", "status": "Completed", "progress": 100},
				{"id": "jp-3", "title": "Module 3: Essential Verbs, Te-Form & Daily Dialogue", "lessons": "8 Lessons • 7.0h", "status": "In Progress", "progress": 45},
				{"id": "jp-4", "title": "Module 4: 100+ Core Kanji & N5 Mock Exam Prep", "lessons": "8 Lessons • 7.0h", "status": "Up Next", "progress": 0},
			},
			"activities": []bson.M{
				{"icon": "smart_display", "title": "HD Video Lectures", "detail": "32 structured self-paced lessons with [JP / EN] subtitles"},
				{"icon": "quiz", "title": "Chapter Checkpoint Quizzes", "detail": "70% pass criteria to unlock next curriculum chapter"},
				{"icon": "mic", "title": "Speaking & Shadowing Drills", "detail": "Pitch-accent & pronunciation repetition exercises"},
				{"icon": "headphones", "title": "Listening & Dictation Labs", "detail": "Native-speed audio comprehension & transcripts"},
			},
			"benefits": []bson.M{
				{"icon": "all_inclusive", "title": "Lifetime Access", "desc": "Unlimited replays, future curriculum updates, and offline PDF/audio bundles."},
				{"icon": "verified", "title": "JLPT N5 Readiness", "desc": "Structured toward official JLPT certification with realistic mock tests."},
				{"icon": "psychology", "title": "AI & Mentor Support", "desc": "Instant checkpoint explanations and 24h instructor doubt resolution."},
				{"icon": "trending_up", "title": "Tracked Mastery", "desc": "Granular watch-time analytics, streak tracking, and skill badges."},
			},
			"roadmap": []bson.M{
				{"level": "JLPT N4", "title": "JLPT N4 Elementary Japanese", "lessons": 44, "hours": 34, "modules": []string{"Transitive vs Intransitive Verbs & Potential Form", "Honorifics (Keigo Basics) & Giving/Receiving", "300+ Kanji & Everyday Reading Comprehension"}, "requirement": "Locked • Requires JLPT N5 Completion or Upgrade"},
				{"level": "JLPT N3", "title": "JLPT N3 Intermediate Masterclass", "lessons": 60, "hours": 50, "modules": []string{"Natural Conversational Connectors & Passive/Causative", "News Vocabulary & Intermediate Reading Passages", "650+ Compound Kanji & Business Contexts"}, "requirement": "Locked • Requires N4 Mastery or Upgrade"},
				{"level": "JLPT N2", "title": "JLPT N2 Upper-Intermediate Fluency", "lessons": 72, "hours": 64, "modules": []string{"Formal Written Grammar & Editorial Analysis", "Rapid Native Audio & Workplace Keigo Fluency", "1,000+ Kanji & N2 Timed Mock Examinations"}, "requirement": "Locked • Requires N3 Mastery or Upgrade"},
				{"level": "JLPT N1", "title": "JLPT N1 Native-Level Mastery", "lessons": 85, "hours": 80, "modules": []string{"Academic, Literary & Legal Japanese Structures", "Abstract Nuance, Idioms & Simultaneous Listening", "2,000+ Joyo Kanji & Full N1 Certification Prep"}, "requirement": "Locked • Requires N2 Mastery or Upgrade"},
			},
		},
	}

	if _, err := coll.InsertMany(ctx, licenses); err != nil {
		log.Printf("[MongoDB] Warning seeding course_licenses: %v", err)
	} else {
		log.Println("[MongoDB] Seeded course_licenses into CourseData cluster.")
	}
}
