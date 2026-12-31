package config

import (
	"os"
	"strconv"

	"github.com/joho/godotenv"
)

type Config struct {
	Port                   string
	Env                    string
	MongoDBURL             string
	MongoDBCourseDataURL   string
	MongoDBProgressURL     string
	MongoDBMaterialsURL    string
	MongoDBPracticeURL     string
	MongoDBLeaderURL       string
	MongoDBNotesURL        string
	MongoDBName            string
	RedisAddr              string
	RedisPassword          string
	RedisDB                int
	JWTSecret              string
	AllowedOrigin          string
	LoginQueueWorkers      int
	LoginQueueCapacity     int
	LoginQueueTimeoutSec   int
	MaxFailedAttempts      int
	LockoutDurationMinutes int
	AuditRetentionDays     int
	IPRateLimitPerMin         int
	SupabaseSharedPooler      string
	SMTPHost                  string
	SMTPPort                  string
	SMTPUser                  string
	SMTPPass                  string
	SMTPFrom                  string
	WeeklyReportIntervalHours int
	CloudflareAccountID          string
	CloudflareR2Bucket           string
	CloudflareR2AccessKeyID      string
	CloudflareR2SecretAccessKey  string
	CloudflareR2Endpoint         string
	CloudflarePublicVideoBaseURL string
	CloudflareStreamAPIToken     string
}

func LoadConfig() *Config {
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env")

	port := getEnv("PORT", "8081")
	env := getEnv("ENV", "development")
	mongoURL := getEnv("MONGODB_URL_LOGIN", getEnv("MONGODB_URL", "mongodb+srv://fledgeacademy1:course+login@courselogin.i66cn9v.mongodb.net/"))
	mongoCourseDataURL := getEnv("MONGODB_URL_COURESE_DATA", getEnv("MONGODB_URL_COURSE_DATA", "mongodb+srv://fledgeacademy1_db_user:nWpQo9VAM9fyhXVm@coursedata.cvfeuhz.mongodb.net/?compressors=zlib"))
	mongoProgressURL := getEnv("MONGODB_DB_COURSE_PROGRESS", getEnv("MONGODB_URL_COURSE_PROGRESS", ""))
	mongoMaterialsURL := getEnv("MONGODB_DB_MATERIALS", getEnv("MONGODB_URL_MATERIALS", ""))
	mongoPracticeURL := getEnv("MONGODB_DB_PRACTICE", getEnv("MONGODB_URL_PRACTICE", ""))
	mongoLeaderURL := getEnv("MONGODB_LEADER", getEnv("mongodb_leader", getEnv("MONGODB_DB_LEADER", getEnv("MONGODB_URL_LEADER", ""))))
	mongoNotesURL := getEnv("MONGODB_NOTES", getEnv("MONGODB_DB_NOTES", getEnv("MONGODB_URL_NOTES", "")))
	mongoDB := getEnv("MONGODB_DB", "courselms")
	supabasePooler := getEnv("SUPABASE_SHARED_POOLER", "postgresql://postgres.hwlleqywydmothcebmub:Z2zus!a-SpZVP5r@aws-1-ca-central-1.pooler.supabase.com:5432/postgres")
	redisAddr := getEnv("REDIS_ADDR", "localhost:6379")
	redisPass := getEnv("REDIS_PASSWORD", "")
	jwtSecret := getEnv("JWT_SECRET", "fledge-course-lms-jwt-secure-key-2024")
	allowedOrigin := getEnv("ALLOWED_ORIGIN", "*")

	redisDB, _ := strconv.Atoi(getEnv("REDIS_DB", "0"))
	workers, _ := strconv.Atoi(getEnv("LOGIN_QUEUE_WORKERS", "10"))
	if workers <= 0 {
		workers = 10
	}
	capacity, _ := strconv.Atoi(getEnv("LOGIN_QUEUE_CAPACITY", "500"))
	if capacity <= 0 {
		capacity = 500
	}
	timeoutSec, _ := strconv.Atoi(getEnv("LOGIN_QUEUE_TIMEOUT_SEC", "5"))
	if timeoutSec <= 0 {
		timeoutSec = 5
	}

	maxFailed, _ := strconv.Atoi(getEnv("MAX_FAILED_LOGIN_ATTEMPTS", "3"))
	if maxFailed <= 0 {
		maxFailed = 3
	}

	lockoutMin, _ := strconv.Atoi(getEnv("ACCOUNT_LOCKOUT_DURATION_MINUTES", "15"))
	if lockoutMin <= 0 {
		lockoutMin = 15
	}

	retentionDays, _ := strconv.Atoi(getEnv("AUDIT_RETENTION_DAYS", "90"))
	if retentionDays <= 0 {
		retentionDays = 90
	}

	ipLimit, _ := strconv.Atoi(getEnv("IP_RATE_LIMIT_PER_MIN", "60"))
	if ipLimit <= 0 {
		ipLimit = 60
	}

	smtpHost := getEnv("SMTP_HOST", "")
	smtpPort := getEnv("SMTP_PORT", "587")
	smtpUser := getEnv("SMTP_USER", "")
	smtpPass := getEnv("SMTP_PASS", "")
	smtpFrom := getEnv("SMTP_FROM", smtpUser)
	weeklyHours, _ := strconv.Atoi(getEnv("WEEKLY_REPORT_INTERVAL_HOURS", "168"))
	if weeklyHours <= 0 {
		weeklyHours = 168
	}

	cfAccountID := getEnv("CLOUDFLARE_ACCOUNT_ID", "")
	cfBucket := getEnv("CLOUDFLARE_R2_BUCKET", "")
	cfAccessKey := getEnv("CLOUDFLARE_R2_ACCESS_KEY_ID", "")
	cfSecretKey := getEnv("CLOUDFLARE_R2_SECRET_ACCESS_KEY", "")
	cfEndpoint := getEnv("CLOUDFLARE_R2_ENDPOINT", "")
	if cfEndpoint == "" && cfAccountID != "" {
		cfEndpoint = "https://" + cfAccountID + ".r2.cloudflarestorage.com"
	}
	cfPublicBase := getEnv("CLOUDFLARE_PUBLIC_VIDEO_BASE_URL", "")
	cfStreamToken := getEnv("CLOUDFLARE_STREAM_API_TOKEN", "")

	return &Config{
		Port:                   port,
		Env:                    env,
		MongoDBURL:             mongoURL,
		MongoDBCourseDataURL:   mongoCourseDataURL,
		MongoDBProgressURL:     mongoProgressURL,
		MongoDBMaterialsURL:    mongoMaterialsURL,
		MongoDBPracticeURL:     mongoPracticeURL,
		MongoDBLeaderURL:       mongoLeaderURL,
		MongoDBNotesURL:        mongoNotesURL,
		MongoDBName:            mongoDB,
		RedisAddr:              redisAddr,
		RedisPassword:          redisPass,
		RedisDB:                redisDB,
		JWTSecret:              jwtSecret,
		AllowedOrigin:          allowedOrigin,
		LoginQueueWorkers:      workers,
		LoginQueueCapacity:     capacity,
		LoginQueueTimeoutSec:   timeoutSec,
		MaxFailedAttempts:      maxFailed,
		LockoutDurationMinutes: lockoutMin,
		AuditRetentionDays:     retentionDays,
		IPRateLimitPerMin:         ipLimit,
		SupabaseSharedPooler:      supabasePooler,
		SMTPHost:                  smtpHost,
		SMTPPort:                  smtpPort,
		SMTPUser:                  smtpUser,
		SMTPPass:                  smtpPass,
		SMTPFrom:                  smtpFrom,
		WeeklyReportIntervalHours: weeklyHours,
		CloudflareAccountID:          cfAccountID,
		CloudflareR2Bucket:           cfBucket,
		CloudflareR2AccessKeyID:      cfAccessKey,
		CloudflareR2SecretAccessKey:  cfSecretKey,
		CloudflareR2Endpoint:         cfEndpoint,
		CloudflarePublicVideoBaseURL: cfPublicBase,
		CloudflareStreamAPIToken:     cfStreamToken,
	}
}

func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}
