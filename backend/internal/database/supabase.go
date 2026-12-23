package database

import (
	"context"
	"fmt"
	"log"
	"time"

	"courselms/backend/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SupabaseStorage struct {
	Pool *pgxpool.Pool
}

func InitSupabasePool(connString string) (*SupabaseStorage, error) {
	if connString == "" {
		return nil, fmt.Errorf("empty supabase shared pooler connection string")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	config, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Supabase pooler URL: %w", err)
	}

	// Optimized for Supabase Pooler session or transaction mode
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	config.MaxConns = 25
	config.MinConns = 2
	config.MaxConnLifetime = 30 * time.Minute
	config.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize pgxpool for Supabase: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("failed to ping Supabase pooler: %w", err)
	}

	log.Println("[Supabase] Successfully connected to Supabase Shared Pooler (PostgreSQL)")
	return &SupabaseStorage{Pool: pool}, nil
}

// GetUserByEmail queries credentials and status from public.auth_credentials
func (s *SupabaseStorage) GetUserByEmail(ctx context.Context, email string) (*models.User, error) {
	query := `
		SELECT uid, email, password_hash, role, name, status, failed_attempts, locked_until, last_failed_at, mfa_enabled, created_at, updated_at
		FROM public.auth_credentials
		WHERE email = $1
	`
	var user models.User
	var uid string
	var lockedUntil, lastFailedAt *time.Time

	row := s.Pool.QueryRow(ctx, query, email)
	err := row.Scan(
		&uid,
		&user.Email,
		&user.Password,
		&user.Role,
		&user.Name,
		&user.Status,
		&user.FailedAttempts,
		&lockedUntil,
		&lastFailedAt,
		&user.MFAEnabled,
		&user.CreatedAt,
		&user.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	user.UID = uid
	user.LockedUntil = lockedUntil
	user.LastFailedAt = lastFailedAt

	// Fetch allocations
	allocations, _ := s.GetUserAllocations(ctx, uid)
	user.Allocations = allocations

	return &user, nil
}

// GetUserAllocations retrieves all granted resource IDs for a user UID
func (s *SupabaseStorage) GetUserAllocations(ctx context.Context, uid string) ([]string, error) {
	query := `
		SELECT resource_id
		FROM public.user_resource_allocations
		WHERE uid = $1 AND (expires_at IS NULL OR expires_at > NOW())
	`
	rows, err := s.Pool.Query(ctx, query, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var allocations []string
	for rows.Next() {
		var resID string
		if err := rows.Scan(&resID); err == nil {
			allocations = append(allocations, resID)
		}
	}
	return allocations, nil
}

// UpdateUserFailedAttempts updates failed count and optional lockout timestamp
func (s *SupabaseStorage) UpdateUserFailedAttempts(ctx context.Context, email string, failedCount int, lockedUntil *time.Time) error {
	status := "active"
	if lockedUntil != nil && lockedUntil.After(time.Now().UTC()) {
		status = "locked"
	}

	query := `
		UPDATE public.auth_credentials
		SET failed_attempts = $1, locked_until = $2, status = $3, last_failed_at = NOW(), updated_at = NOW()
		WHERE email = $4
	`
	_, err := s.Pool.Exec(ctx, query, failedCount, lockedUntil, status, email)
	return err
}

// ResetUserFailedAttempts clears failures and restores active status
func (s *SupabaseStorage) ResetUserFailedAttempts(ctx context.Context, email string) error {
	query := `
		UPDATE public.auth_credentials
		SET failed_attempts = 0, locked_until = NULL, status = 'active', updated_at = NOW()
		WHERE email = $1
	`
	_, err := s.Pool.Exec(ctx, query, email)
	return err
}

// CheckResourceAccess verifies whether a given UID has access to a specific resource
func (s *SupabaseStorage) CheckResourceAccess(ctx context.Context, uid, resourceID string) (bool, error) {
	query := `
		SELECT 1
		FROM public.user_resource_allocations
		WHERE uid = $1 AND resource_id = $2 AND (expires_at IS NULL OR expires_at > NOW())
		LIMIT 1
	`
	var exists int
	err := s.Pool.QueryRow(ctx, query, uid, resourceID).Scan(&exists)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// UpsertAuthUser stores or updates user credentials in Supabase public.auth_credentials
// and generates a canonical UUID uid if the user does not already have one.
func (s *SupabaseStorage) UpsertAuthUser(ctx context.Context, user *models.User) (string, error) {
	if user.UID == "" {
		user.UID = uuid.New().String()
	}
	status := user.Status
	if status == "" {
		status = "active"
	}
	role := user.Role
	if role == "" {
		role = "recorded"
	}
	name := user.Name
	if name == "" {
		name = "Learner"
	}

	query := `
		INSERT INTO public.auth_credentials
			(uid, email, password_hash, role, name, status, failed_attempts, locked_until, mfa_enabled, created_at, updated_at)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW(), NOW())
		ON CONFLICT (email) DO UPDATE SET
			uid = COALESCE(NULLIF(public.auth_credentials.uid, ''), EXCLUDED.uid),
			password_hash = CASE WHEN EXCLUDED.password_hash <> '' THEN EXCLUDED.password_hash ELSE public.auth_credentials.password_hash END,
			role = EXCLUDED.role,
			name = EXCLUDED.name,
			status = EXCLUDED.status,
			mfa_enabled = EXCLUDED.mfa_enabled,
			updated_at = NOW()
		RETURNING uid
	`
	var assignedUID string
	err := s.Pool.QueryRow(
		ctx,
		query,
		user.UID,
		user.Email,
		user.Password,
		role,
		name,
		status,
		user.FailedAttempts,
		user.LockedUntil,
		user.MFAEnabled,
	).Scan(&assignedUID)
	if err != nil {
		return user.UID, err
	}
	user.UID = assignedUID
	return assignedUID, nil
}

func (s *SupabaseStorage) Close() {
	if s.Pool != nil {
		s.Pool.Close()
	}
}
