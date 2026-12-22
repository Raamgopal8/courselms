# End-to-End Macroservices Architecture & Setup Guide: Go, Redis, MongoDB Atlas, Cloudflare & Load Balancers

This document provides complete, production-grade instructions for the **Go Macroservice**, **System Queue Authentication Engine**, **Account Lockout & Brute-Force Protection**, **Enterprise Scalability Architecture**, **SIEM-Ready Auditability Engine**, **MongoDB Atlas**, **Redis**, and **Load Balancers** synced with the **Astro Frontend**.

---

## 1. High-Level System Architecture

```mermaid
flowchart TD
    Client["Astro LMS Frontend (Web/SSR)"] -->|"HTTPS Requests"| CF["Cloudflare (WAF, DNS, SSL, Edge Cache)"]
    CF -->|"Edge Reverse Proxy / Tunnel"| LB["Load Balancer Gateway (:8080)<br/>Go LBMesh / Nginx"]
    
    LB -->|"Least-Conn / Round-Robin"| Node1["Macroservice Instance 1 (:8081)"]
    LB -->|"Least-Conn / Round-Robin"| Node2["Macroservice Instance 2 (:8082)"]
    LB -->|"Least-Conn / Round-Robin"| Node3["Macroservice Instance 3 (:8083)"]
    
    subgraph MacroserviceCore ["Macroservice Engine (Go)"]
        Router["Gin Router + Security Middleware"]
        LoginQueue["System Login Queue Worker Pool<br/>(10 Concurrent Workers, 500 Buffer)"]
        LockoutCheck["Fast Redis O(1) Lockout Gate"]
        AuthSvc["JWT Auth & Session Service"]
        AuditEngine["Async Buffered Audit Stream (5,000 Buffer)"]
    end
    
    Node1 --> Router
    Router --> LoginQueue --> LockoutCheck --> AuthSvc
    AuthSvc -.->|"Non-Blocking Event Stream"| AuditEngine
    
    LockoutCheck -->|"Sub-ms Lockout Cache & Stream"| Redis[("Redis Cache (:6379)")]
    AuditEngine -->|"Real-time SIEM Stream"| Redis
    AuditEngine -->|"Batched Bulk Inserts (TTL 90d)"| MongoAudit[("MongoDB Atlas: audit_logs")]
    AuthSvc -->|"Indexed User Accounts & BCrypt"| Mongo[("MongoDB Atlas: users")]
```

---

## 2. Directory Structure

```text
courselms/
├── BACKEND_SETUP_GUIDE.md        # Architecture & operational guide
├── astro.config.mjs
├── package.json
├── src/                          # Astro Frontend
│   ├── lib/
│   │   └── api.ts                # Centralized API Client (Synced with Go & Load Balancer)
│   └── pages/
│       └── main.jsx              # Login Page (Queue & Lockout aware with resilient fallback)
└── backend/                      # Go Macroservice & Load Balancers
    ├── .env                      # Live Environment Variables
    ├── .env.example
    ├── go.mod                    # Go Module definition
    ├── go.sum                    # Checksums
    ├── Dockerfile                # Multi-stage Container build
    ├── docker-compose.yml        # Scaled 3-node cluster + Load Balancer + Redis
    ├── nginx.conf                # Alternate Nginx Load Balancer config
    ├── bin/                      # Compiled production binaries
    │   ├── server                # Macroservice executable
    │   └── loadbalancer          # Gateway load balancer executable
    ├── cmd/
    │   ├── server/
    │   │   └── main.go           # Macroservice Entry Point (:8081)
    │   └── loadbalancer/
    │       └── main.go           # High-Performance Go Load Balancer Gateway (:8080)
    └── internal/
        ├── audit/                # High-Throughput Async Audit Logging Subsystem
        ├── config/               # Environment Configuration Loader
        ├── database/             # MongoDB Atlas & Redis Connectors, Indexes + Seeder
        ├── handlers/             # Auth & SIEM Audit API Handlers
        ├── middleware/           # CORS & Cloudflare Header Parsers
        ├── models/               # Domain Models (User, AuditLog, QueueStats)
        └── queue/                # System Concurrency Login Queue Engine + Lockout Gate
```

---

## 3. Enterprise Features: Lockout, Scalability & Auditability

### 3.1 Feature 1: Account Lockout & Temporary Blocking
To defend against automated credential stuffing, distributed brute-force attacks, and password guessing, the system enforces a strict dual-layer account lockout policy:

1. **Configurable Thresholds**:
   - `MAX_FAILED_LOGIN_ATTEMPTS=5` (locks the account upon 5 consecutive failed attempts).
   - `ACCOUNT_LOCKOUT_DURATION_MINUTES=15` (locks the account for 15 minutes).
2. **Dual-Layer Enforcement**:
   - **Layer 1: Redis Fast-Fail Gate**: Upon lockout, a key `account:lockout:<email>` is stored in Redis with an exact TTL matching the lockout duration. Inbound brute-force requests are rejected at the memory layer in `< 1ms` without placing any read load on MongoDB Atlas.
   - **Layer 2: MongoDB Persistence**: The user's document in the `users` collection is updated with `failed_attempts`, `locked_until`, `last_failed_at`, and `status = "locked"`.
3. **Attempt Countdown Feedback**:
   - Each failed attempt returns the exact remaining attempts:
     ```json
     {
       "success": false,
       "message": "Invalid email or password. 3 attempt(s) remaining before account lockout.",
       "remainingAttempts": 3
     }
     ```
4. **HTTP 423 Locked Response**:
   - When locked, subsequent attempts immediately return `HTTP 423 Locked`:
     ```json
     {
       "success": false,
       "message": "Account is temporarily locked due to multiple failed login attempts. Please try again in 14 minutes and 32 seconds.",
       "lockoutRemainingMs": 872000,
       "remainingAttempts": 0
     }
     ```
5. **Automatic Lock Expiration & Self-Healing**:
   - Once the lockout window expires (`time.Now().UTC().After(*user.LockedUntil)`), the user is automatically granted permission to authenticate. Upon successful login, the failure count is reset to `0`, `status` is restored to `"active"`, the Redis cache key is invalidated, and an `AUTH_ACCOUNT_UNLOCKED` audit event is published.

---

### 3.2 Feature 2: Scalability for Millions of Users & High Concurrency
Designed to handle millions of registered student accounts and massive surges of concurrent logins (e.g., at the start of a semester or live exam):

1. **Enterprise MongoDB Indexing (`backend/internal/database/db.go`)**:
   - `users.email` (Unique B-Tree): Guarantees sub-millisecond account lookups across millions of user records.
   - `users.status` + `users.locked_until` (Compound Index): Enables fast query filtering without collection scans.
   - `audit_logs.timestamp` (Automatic TTL Index): MongoDB automatically purges audit logs older than `AUDIT_RETENTION_DAYS=90` in the background, keeping index sizes optimal and storage predictable.
   - `audit_logs.email`, `audit_logs.event_type`, `audit_logs.ip_address`: Supports lightning-fast SIEM queries and security investigations.
2. **System Login Queue Worker Pool (`backend/internal/queue/login_queue.go`)**:
   - Incoming login requests are enqueued into a buffered Go channel (`LOGIN_QUEUE_CAPACITY=500`).
   - A fixed worker pool (`LOGIN_QUEUE_WORKERS=10`) concurrently consumes jobs and executes bcrypt validations.
   - **Protection Against Server Meltdown**: If traffic surges beyond queue capacity, excess requests are rejected with `503 Service Unavailable` rather than allowing thousands of unconstrained goroutines to overwhelm MongoDB Atlas connection pools.
3. **Load Balancer Gateway (`backend/cmd/loadbalancer/main.go`)**:
   - Distributes incoming HTTPS requests across multiple horizontal Go macroservice instances (`:8081`, `:8082`, `:8083`) using `least-conn` or `round-robin` load balancing.
   - Real-time active health checking automatically pulls down failed backend instances without dropping client requests.

---

### 3.3 Feature 3: SIEM-Ready Auditability Engine
Every security-relevant action is recorded and retained for compliance (SOC 2, ISO 27001, GDPR):

1. **Audit Event Taxonomy**:
   - `AUTH_LOGIN_SUCCESS`: Successful authentication with issued JWT.
   - `AUTH_LOGIN_FAILED`: Failed credential validation with attempt counter.
   - `AUTH_ACCOUNT_LOCKED`: Lockout triggered after threshold exceeded.
   - `AUTH_ACCOUNT_UNLOCKED`: Account restored after lockout expiration.
   - `AUTH_PASSWORD_CHANGE`: User credential updates (`/api/v1/auth/password/change`).
   - `AUTH_MFA_ENABLED` / `AUTH_MFA_DISABLED`: Multi-factor authentication settings changed (`/api/v1/auth/mfa/toggle`).
   - `AUTH_SUSPICIOUS_ACTIVITY`: Attempted logins on locked accounts or tampering.
   - `AUTH_RATE_LIMIT_EXCEEDED`: Traffic spikes saturating queue limits.
2. **Zero-Latency Non-Blocking Architecture (`backend/internal/audit/audit_service.go`)**:
   - Audit logs are dispatched via a buffered channel (`bufferSize = 5000`) so user authentication requests are **never delayed** by audit persistence operations.
   - A dedicated background flusher writes batches of events to MongoDB `audit_logs` every 1 second or whenever a batch of 100 events accumulates.
   - Also pushes real-time event JSON to Redis stream/list `lms:audit:stream` for external SIEM integration (Splunk, Datadog, Elastic).
3. **Audit Query Endpoints (Authenticated)**:
   - **Query Historical Logs**:
     ```http
     GET /api/v1/audit/logs?email=user@gmail.com&eventType=AUTH_LOGIN_FAILED&limit=20&offset=0
     ```
   - **Aggregated Security Statistics**:
     ```http
     GET /api/v1/audit/stats
     ```
     *Response:*
     ```json
     {
       "success": true,
       "stats": {
         "totalEvents": 1420,
         "successfulLogins": 1180,
         "failedLogins": 195,
         "accountsLocked": 12,
         "passwordChanges": 18,
         "mfaEvents": 9,
         "suspiciousEvents": 6
       }
     }
     ```

---

## 4. Database Layer: MongoDB Atlas & Redis Setup

### 4.1 MongoDB Atlas Connection
Your MongoDB Atlas cluster connection is configured in `backend/.env`:

```env
MONGODB_URL=mongodb+srv://fledgeacademy1:course+login@courselogin.i66cn9v.mongodb.net/
MONGODB_DB=courselms
```

### 4.2 Automated Default Users Seeding
When the backend starts up, `database.SeedDefaultUsers()` automatically checks the `users` collection. If empty, it securely hashes and seeds the following initial cohort accounts:

| Email | Password | Role | Name | Dashboard Route |
| :--- | :--- | :--- | :--- | :--- |
| `user2@gmail.com` | `789` | `recorded` | Alex | `/recorded/dashboard5ak3` |

Passwords are automatically hashed with `bcrypt`.

---

## 5. Running the Macroservices

### Quick Run (Locally with Compiled Binaries):
```bash
# 1. Run the Macroservice Engine
cd backend
./bin/server

# 2. In another terminal, run the Load Balancer Gateway
cd backend
./bin/loadbalancer
```

### Multi-Instance Cluster via Docker Compose:
```bash
cd backend
docker-compose up --build -d
```
This spins up:
- Redis (`:6379`)
- Backend Instance 1 (`:8081`)
- Backend Instance 2 (`:8082`)
- Backend Instance 3 (`:8083`)
- Load Balancer Gateway (`:8080`)

---

## 6. Cloudflare Configuration

When deploying to production, point Cloudflare to your Load Balancer gateway:

1. **Cloudflare Tunnel (`cloudflared`)**:
   ```bash
   cloudflared tunnel route dns courselms-backend api.yourdomain.com
   ```
   Configure ingress to point `api.yourdomain.com` -> `http://localhost:8080`.
2. **Cloudflare Headers Handled**:
   - `CF-Connecting-IP`: Real client IP (used for IP rate limiting & audit logs).
   - `CF-Ray`: Unique Cloudflare request trace ID.
   - `CF-IPCountry`: Geo-location country code.

---

## 7. Astro Frontend Integration

### 7.1 Unified API Client (`src/lib/api.ts`)
Configured to route requests to the load balancer (`http://localhost:8080` or `import.meta.env.PUBLIC_API_URL`):

```typescript
import { fetchWithAuth } from '../lib/api';

const resp = await fetchWithAuth('/api/v1/auth/login', {
  method: 'POST',
  body: JSON.stringify({ email, password }),
});
```

### 7.2 Login Page (`src/pages/main.jsx`)
- Sends credentials through the Go macroservice and system queue.
- Surfaces live queue processing indicators (`Processed via queue (Depth: X, Workers: Y)`).
- Intercepts `HTTP 423 Locked` responses and displays countdown lock notices.
- Stores JWT session token in `localStorage.authToken`.
- Preserves resilient offline fallback only when the backend server is completely unreachable.

---

## 8. API Reference

| Endpoint | Method | Auth | Description |
| :--- | :--- | :--- | :--- |
| `/health` | GET | None | Microservice health check & queue diagnostics |
| `/api/v1/auth/login` | POST | None | Concurrency-queued login with lockout protection |
| `/api/v1/auth/queue-status` | GET | None | Real-time queue worker pool metrics |
| `/api/v1/auth/me` | GET | Bearer | Current user session context |
| `/api/v1/auth/password/change`| POST | Bearer | Update password with audit trail |
| `/api/v1/auth/mfa/toggle` | POST | Bearer | Enable / Disable 2FA |
| `/api/v1/audit/logs` | GET | Bearer | Filterable SIEM audit log query |
| `/api/v1/audit/stats` | GET | Bearer | System-wide audit event totals & metrics |
| `/api/v1/resources/allocated` | GET | Bearer | List all allocated resource IDs for the user's UID |
| `/api/v1/resources/check/:resourceId` | GET | Bearer | Verify if UID is authorized for specific resource |
| `/lb/status` | GET | None | Load balancer node health & connection pool metrics |
