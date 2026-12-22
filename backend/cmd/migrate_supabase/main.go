package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"golang.org/x/crypto/bcrypt"
)

const ddl = `
CREATE EXTENSION IF NOT EXISTS "uuid-ossp";

CREATE TABLE IF NOT EXISTS public.auth_credentials (
    uid UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    email VARCHAR(255) NOT NULL UNIQUE,
    password_hash VARCHAR(255) NOT NULL,
    role VARCHAR(50) NOT NULL DEFAULT 'batch',
    name VARCHAR(255) NOT NULL,
    status VARCHAR(50) NOT NULL DEFAULT 'active',
    failed_attempts INT NOT NULL DEFAULT 0,
    locked_until TIMESTAMPTZ NULL,
    last_failed_at TIMESTAMPTZ NULL,
    mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    mfa_secret VARCHAR(255) NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_auth_credentials_email ON public.auth_credentials(email);
CREATE INDEX IF NOT EXISTS idx_auth_credentials_status_locked ON public.auth_credentials(status, locked_until);

CREATE TABLE IF NOT EXISTS public.user_resource_allocations (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    uid UUID NOT NULL REFERENCES public.auth_credentials(uid) ON DELETE CASCADE,
    resource_type VARCHAR(50) NOT NULL,
    resource_id VARCHAR(100) NOT NULL,
    access_level VARCHAR(50) NOT NULL DEFAULT 'read',
    granted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NULL,
    metadata JSONB NULL DEFAULT '{}'::jsonb,
    CONSTRAINT uq_user_resource UNIQUE (uid, resource_type, resource_id)
);

CREATE INDEX IF NOT EXISTS idx_user_resource_uid ON public.user_resource_allocations(uid);
CREATE INDEX IF NOT EXISTS idx_user_resource_lookup ON public.user_resource_allocations(resource_type, resource_id);
`

func main() {
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env")

	poolerURL := os.Getenv("SUPABASE_SHARED_POOLER")
	if poolerURL == "" {
		poolerURL = "postgresql://postgres.hwlleqywydmothcebmub:Z2zus!a-SpZVP5r@aws-1-ca-central-1.pooler.supabase.com:5432/postgres"
	}

	log.Printf("Connecting to Supabase Shared Pooler...")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	config, err := pgxpool.ParseConfig(poolerURL)
	if err != nil {
		log.Fatalf("ParseConfig failed: %v", err)
	}

	// Supabase Pooler session or transaction mode settings
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		log.Fatalf("pgxpool.NewWithConfig failed: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("Ping failed: %v", err)
	}
	log.Println("Connected to Supabase successfully!")

	log.Println("Applying DDL migrations...")
	_, err = pool.Exec(ctx, ddl)
	if err != nil {
		log.Fatalf("DDL execution failed: %v", err)
	}
	log.Println("DDL executed successfully!")

	// Delete batch and personal routes and data from Supabase
	log.Println("Removing batch and personal records from Supabase...")
	_, err = pool.Exec(ctx, `
		DELETE FROM public.user_resource_allocations 
		WHERE resource_type IN ('batch', 'personal') 
		   OR uid IN (SELECT uid FROM public.auth_credentials WHERE role IN ('batch', 'personal'));
		DELETE FROM public.auth_credentials 
		WHERE role IN ('batch', 'personal') 
		   OR email IN ('user@gmail.com', 'user1@gmail.com');
	`)
	if err != nil {
		log.Printf("Warning during Supabase cleanup: %v", err)
	} else {
		log.Println("Batch and personal records removed from Supabase successfully.")
	}

	// Seed default users if not present
	defaultUsers := []struct {
		Email       string
		Password    string
		Role        string
		Name        string
		Allocations []string
	}{
		{
			Email:       "user2@gmail.com",
			Password:    "789",
			Role:        "recorded",
			Name:        "Alex",
			Allocations: []string{"recorded-video-library", "recorded-transcripts", "recorded-community-chat"},
		},
	}

	for _, u := range defaultUsers {
		var uid string
		err := pool.QueryRow(ctx, "SELECT uid FROM public.auth_credentials WHERE email = $1", u.Email).Scan(&uid)
		if err == pgx.ErrNoRows {
			hash, err := bcrypt.GenerateFromPassword([]byte(u.Password), bcrypt.DefaultCost)
			if err != nil {
				log.Fatalf("Hash error: %v", err)
			}
			err = pool.QueryRow(ctx, `
				INSERT INTO public.auth_credentials (email, password_hash, role, name, status)
				VALUES ($1, $2, $3, $4, 'active')
				RETURNING uid
			`, u.Email, string(hash), u.Role, u.Name).Scan(&uid)
			if err != nil {
				log.Fatalf("Insert user failed: %v", err)
			}
			log.Printf("Seeded user %s (UID: %s)", u.Email, uid)

			// Allocate resources
			for _, resID := range u.Allocations {
				_, err = pool.Exec(ctx, `
					INSERT INTO public.user_resource_allocations (uid, resource_type, resource_id, access_level)
					VALUES ($1, $2, $3, 'read')
					ON CONFLICT (uid, resource_type, resource_id) DO NOTHING
				`, uid, u.Role, resID)
				if err != nil {
					log.Printf("Warning: failed to allocate resource %s to %s: %v", resID, uid, err)
				}
			}
		} else if err != nil {
			log.Printf("Query user %s failed: %v", u.Email, err)
		} else {
			hash, err := bcrypt.GenerateFromPassword([]byte(u.Password), bcrypt.DefaultCost)
			if err == nil {
				_, _ = pool.Exec(ctx, "UPDATE public.auth_credentials SET password_hash = $1, status = 'active', failed_attempts = 0, locked_until = NULL WHERE email = $2", string(hash), u.Email)
			}
			log.Printf("User %s already exists with UID: %s (password synced)", u.Email, uid)
		}
	}

	log.Println("Migration and initial seed completed successfully!")
}
