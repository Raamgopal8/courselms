package audit

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"courselms/backend/internal/database"
	"courselms/backend/internal/models"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type AuditService struct {
	storage    *database.Storage
	eventChan  chan *models.AuditLog
	bufferSize int
	stopChan   chan struct{}
	wg         sync.WaitGroup
}

func NewAuditService(storage *database.Storage, bufferSize int) *AuditService {
	if bufferSize <= 0 {
		bufferSize = 5000
	}

	svc := &AuditService{
		storage:    storage,
		eventChan:  make(chan *models.AuditLog, bufferSize),
		bufferSize: bufferSize,
		stopChan:   make(chan struct{}),
	}

	// Start background batch processor
	svc.wg.Add(1)
	go svc.batchProcessor()

	return svc
}

// LogEvent dispatches an audit log non-blockingly so API requests are never stalled
func (s *AuditService) LogEvent(event *models.AuditLog) {
	if event == nil {
		return
	}
	if event.ID.IsZero() {
		event.ID = primitive.NewObjectID()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}

	select {
	case s.eventChan <- event:
	default:
		// Drop or force log if channel buffer is exhausted
		log.Printf("[AuditService WARNING] Event buffer full! Dropping event: %s for %s", event.EventType, event.Email)
	}
}

func (s *AuditService) batchProcessor() {
	defer s.wg.Done()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var batch []interface{}
	maxBatchSize := 100

	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		coll := s.storage.Mongo.Collection("audit_logs")
		_, err := coll.InsertMany(ctx, batch)
		if err != nil {
			log.Printf("[AuditService ERROR] Failed to flush %d audit logs to MongoDB: %v", len(batch), err)
		}
		batch = nil
	}

	for {
		select {
		case <-s.stopChan:
			flush()
			return
		case event := <-s.eventChan:
			batch = append(batch, event)

			// Also push to Redis stream / list for real-time SIEM / monitoring
			if s.storage.Redis != nil {
				go func(e *models.AuditLog) {
					rCtx, rCancel := context.WithTimeout(context.Background(), 1*time.Second)
					defer rCancel()
					eventJSON, _ := json.Marshal(e)
					_ = s.storage.Redis.LPush(rCtx, "lms:audit:stream", string(eventJSON)).Err()
					_ = s.storage.Redis.LTrim(rCtx, "lms:audit:stream", 0, 9999)
				}(event)
			}

			if len(batch) >= maxBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (s *AuditService) QueryLogs(ctx context.Context, filter models.AuditFilter) ([]models.AuditLog, int64, error) {
	coll := s.storage.Mongo.Collection("audit_logs")

	query := bson.M{}
	if filter.Email != "" {
		query["email"] = filter.Email
	}
	if filter.EventType != "" {
		query["event_type"] = filter.EventType
	}
	if filter.Severity != "" {
		query["severity"] = filter.Severity
	}

	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	total, err := coll.CountDocuments(ctx, query)
	if err != nil {
		return nil, 0, err
	}

	findOptions := options.Find().
		SetSort(bson.D{{Key: "timestamp", Value: -1}}).
		SetSkip(offset).
		SetLimit(limit)

	cursor, err := coll.Find(ctx, query, findOptions)
	if err != nil {
		return nil, 0, err
	}
	defer cursor.Close(ctx)

	var results []models.AuditLog
	if err := cursor.All(ctx, &results); err != nil {
		return nil, 0, err
	}

	return results, total, nil
}

func (s *AuditService) GetStats(ctx context.Context) (*models.AuditStats, error) {
	coll := s.storage.Mongo.Collection("audit_logs")

	total, _ := coll.CountDocuments(ctx, bson.M{})
	success, _ := coll.CountDocuments(ctx, bson.M{"event_type": models.EventLoginSuccess})
	failed, _ := coll.CountDocuments(ctx, bson.M{"event_type": models.EventLoginFailed})
	locked, _ := coll.CountDocuments(ctx, bson.M{"event_type": models.EventAccountLocked})
	passChange, _ := coll.CountDocuments(ctx, bson.M{"event_type": models.EventPasswordChanged})
	mfaEvents, _ := coll.CountDocuments(ctx, bson.M{"event_type": bson.M{"$in": []string{models.EventMFAEnabled, models.EventMFADisabled}}})
	suspicious, _ := coll.CountDocuments(ctx, bson.M{"event_type": models.EventSuspiciousActivity})

	return &models.AuditStats{
		TotalEvents:      total,
		SuccessfulLogins: success,
		FailedLogins:     failed,
		AccountsLocked:   locked,
		PasswordChanges:  passChange,
		MFAEvents:        mfaEvents,
		SuspiciousEvents: suspicious,
	}, nil
}

func (s *AuditService) Stop() {
	close(s.stopChan)
	s.wg.Wait()
}
