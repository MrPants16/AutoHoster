# AutoHoster — Planning

AutoHoster is a self-hosted web dashboard that deploys and manages other websites.
You give it a Git repository; it pulls the code, builds it, and (re)starts the site —
as a Docker container or as a process managed by systemd/PM2 — automatically whenever
the repository changes.

---

## 1. Tech Stack (decided)

| Layer | Choice | Notes |
|---|---|---|
| Backend | **Go** | Control plane (HTTP server) + executor (deploy worker) |
| Database | **MySQL 8.0+** | 8.0+ needed for `SELECT … FOR UPDATE SKIP LOCKED` (job queue) |
| Frontend | **HTMX** | Server-rendered HTML from Go; functional, not pretty |
| Templates | `templ` (typed Go templates) | Fallback: standard `html/template` |
| Styling | Minimal / classless CSS (e.g. vendored Pico.css) | No build step |
| Docker control | Official Go SDK `github.com/docker/docker/client` | Talks to `/var/run/docker.sock` |
| Compose | `docker compose` CLI via `os/exec` | Compose v2 Go library possible later; its API is not stable |
| Reverse proxy | Caddy (admin API) | Automatic HTTPS, zero-downtime route switching |

**No Node / npm toolchain.** HTMX (and any extra JS such as Alpine.js or xterm.js) is
vendored as static files and embedded into the Go binary with `go:embed`.

### Go libraries (proposed)

| Purpose | Library |
|---|---|
| HTTP router | `github.com/go-chi/chi/v5` |
| MySQL driver | `github.com/go-sql-driver/mysql` (DSN with `parseTime=true`) |
| Queries | `sqlc` (generates typed Go from SQL) |
| Migrations | `github.com/pressly/goose/v3` |
| Templates | `github.com/a-h/templ` |
| Password hashing | `golang.org/x/crypto/argon2` |
| TOTP 2FA | `github.com/pquerna/otp` |
| Config | Environment variables + optional TOML file |
| Logging | `log/slog` (standard library) |

---

## 2. Architecture

```
 ┌──────────────┐   webhook / poll   ┌──────────────────────────────┐
 │ Git host     │ ─────────────────▶ │  autohoster server (Go)      │
 │ (GitHub etc.)│                    │  - HTMX dashboard            │
 └──────────────┘                    │  - REST/HTML endpoints       │
                                     │  - webhook receiver          │
                                     │  - poller                    │
                                     └──────────────┬───────────────┘
                                                    │ enqueue job
                                             ┌──────▼──────┐
                                             │   MySQL     │  sites, deployments, jobs, logs
                                             └──────┬──────┘
                                                    │ claim job (SKIP LOCKED)
                                     ┌──────────────▼───────────────┐
                                     │  autohoster executor (Go)    │  only process with docker.sock
                                     │  git fetch → build → restart │
                                     └──────────────┬───────────────┘
                     ┌──────────────────────────────┼─────────────────────────┐
               Docker containers              systemd / PM2              Caddy (routing + TLS)
```

- **Server** and **executor** are two processes (same binary, two subcommands:
  `autohoster serve`, `autohoster executor`).
- The web-facing server **never** touches the Docker socket. Only the executor does.
- They communicate only through MySQL (job table). Later the executor becomes a
  remote **agent** for multi-host support by swapping the transport.

---

## 3. Deploy Pipeline

1. **Trigger** — one of:
   - Webhook `POST /hooks/{siteId}` (verify HMAC `X-Hub-Signature-256`, constant-time compare)
   - Poller: `git ls-remote origin refs/heads/<branch>` every N seconds, compare to last deployed SHA
   - Manual "Deploy" button / API call
2. **Enqueue** — insert a `deployments` row (`queued`) and a `jobs` row.
3. **Fetch** — executor claims the job, then in `/var/lib/autohoster/sites/{siteId}/src`:
   `git fetch origin && git reset --hard origin/<branch>`.
4. **Build** — via the site's runtime adapter (e.g. `docker build -t site-{id}:{sha}`).
5. **Start (blue-green)** — start the new container on a new internal port.
6. **Health check** — HTTP GET on the configured path until healthy or timeout.
7. **Switch** — update the Caddy route to the new container.
8. **Cleanup** — stop the old container; keep the last N images for rollback.
9. **Record** — mark deployment `healthy` or `failed`; a failed deploy leaves the old
   version running.

Live build/run logs are streamed to the browser with **Server-Sent Events** using the
HTMX SSE extension.

---

## 4. Runtime Adapters

Every way of running a site implements one Go interface:

```go
type RuntimeAdapter interface {
	Build(ctx context.Context, site Site, commitSha string, logs io.Writer) (artifactRef string, err error)
	Start(ctx context.Context, site Site, artifactRef string) (endpoint string, err error)
	Stop(ctx context.Context, site Site) error
	HealthCheck(ctx context.Context, site Site, endpoint string) (bool, error)
	StreamLogs(ctx context.Context, site Site, out io.Writer) error
}
```

| Adapter | Build | Restart | Phase |
|---|---|---|---|
| `dockerfile` | Docker SDK `ImageBuild` | Blue-green container swap | 1 |
| `compose` | `docker compose build` | `docker compose up -d` | 4 |
| `systemd` | Repo build command (e.g. `npm ci && npm run build`) | `systemctl restart site-{id}` | 4 |
| `pm2` | Repo build command | `pm2 reload site-{id}` | 4 |

> Note: Go requires exported names to be PascalCase (`Build`, `RuntimeAdapter`);
> unexported functions and variables use camelCase (`claimNextJob`, `siteId`).

---

## 5. Data Model (MySQL)

```sql
CREATE TABLE users (
    id            BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    username      VARCHAR(64)  NOT NULL UNIQUE,
    password_hash VARCHAR(255) NOT NULL,          -- argon2id
    totp_secret   VARBINARY(255) NULL,            -- encrypted
    created_at    DATETIME(6)  NOT NULL
);

CREATE TABLE sites (
    id                BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    name              VARCHAR(128) NOT NULL UNIQUE,
    repo_url          VARCHAR(512) NOT NULL,
    branch            VARCHAR(255) NOT NULL DEFAULT 'main',
    runtime_type      ENUM('dockerfile','compose','systemd','pm2') NOT NULL,
    build_config      JSON         NULL,          -- dockerfile path, build cmd, ports...
    domain            VARCHAR(255) NULL,
    internal_port     INT UNSIGNED NULL,
    health_check_path VARCHAR(255) NOT NULL DEFAULT '/',
    deploy_key        VARBINARY(4096) NULL,       -- encrypted SSH private key
    webhook_secret    VARBINARY(255)  NULL,       -- encrypted
    env_vars          VARBINARY(65535) NULL,      -- encrypted JSON
    auto_deploy       BOOLEAN      NOT NULL DEFAULT TRUE,
    poll_interval_sec INT UNSIGNED NULL,          -- NULL = webhook only
    created_at        DATETIME(6)  NOT NULL,
    updated_at        DATETIME(6)  NOT NULL
);

CREATE TABLE deployments (
    id           BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    site_id      BIGINT UNSIGNED NOT NULL,
    commit_sha   CHAR(40)     NOT NULL,
    trigger_type ENUM('webhook','poll','manual','rollback') NOT NULL,
    status       ENUM('queued','building','starting','healthy','failed','rolled_back') NOT NULL,
    artifact_ref VARCHAR(255) NULL,               -- e.g. image tag site-12:abc123
    error        TEXT         NULL,
    started_at   DATETIME(6)  NULL,
    finished_at  DATETIME(6)  NULL,
    created_at   DATETIME(6)  NOT NULL,
    FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE,
    INDEX idx_deployments_site (site_id, created_at)
);

CREATE TABLE jobs (
    id            BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    deployment_id BIGINT UNSIGNED NOT NULL,
    status        ENUM('pending','running','done','failed') NOT NULL DEFAULT 'pending',
    locked_by     VARCHAR(128) NULL,              -- executor id
    locked_at     DATETIME(6)  NULL,
    attempts      INT UNSIGNED NOT NULL DEFAULT 0,
    created_at    DATETIME(6)  NOT NULL,
    FOREIGN KEY (deployment_id) REFERENCES deployments(id) ON DELETE CASCADE,
    INDEX idx_jobs_pending (status, created_at)
);

CREATE TABLE deploy_logs (
    id            BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    deployment_id BIGINT UNSIGNED NOT NULL,
    stream        ENUM('stdout','stderr','system') NOT NULL,
    line          TEXT         NOT NULL,
    created_at    DATETIME(6)  NOT NULL,
    FOREIGN KEY (deployment_id) REFERENCES deployments(id) ON DELETE CASCADE,
    INDEX idx_logs_deployment (deployment_id, id)
);
```

Job claiming (executor):

```sql
START TRANSACTION;
SELECT id FROM jobs
 WHERE status = 'pending'
 ORDER BY created_at
 LIMIT 1
 FOR UPDATE SKIP LOCKED;
UPDATE jobs SET status = 'running', locked_by = ?, locked_at = NOW(6), attempts = attempts + 1 WHERE id = ?;
COMMIT;
```

All timestamps are stored in UTC.

---

## 6. Project Layout (proposed)

```
AutoHoster/
├── cmd/autohoster/main.go        # subcommands: serve, executor, migrate, user add
├── internal/
│   ├── config/                   # env / TOML config loading
│   ├── db/                       # sqlc output, connection setup
│   │   ├── migrations/           # goose SQL migrations
│   │   └── queries/              # .sql files for sqlc
│   ├── server/                   # chi router, handlers, middleware, auth, sessions
│   ├── web/                      # templ components (.templ) + static/ (htmx.min.js, css)
│   ├── webhook/                  # signature verification per git host
│   ├── poller/                   # git ls-remote polling loop
│   ├── executor/                 # job loop, pipeline orchestration
│   ├── runtime/                  # RuntimeAdapter + dockerfile/compose/systemd/pm2
│   ├── gitops/                   # clone/fetch with deploy keys
│   ├── proxy/                    # Caddy admin API client
│   └── secrets/                  # AES-256-GCM encryption of secrets at rest
├── deploy/                       # systemd units, example docker-compose for MySQL
├── PLANNING.md
└── README.md
```

---

## 7. Security & Privacy

- **Docker socket = root.** Only the executor process has access; consider
  `docker-socket-proxy` to whitelist API calls.
- **Dashboard auth:** argon2id passwords, TOTP 2FA, secure/HttpOnly/SameSite cookies,
  CSRF tokens on all state-changing forms (HTMX sends them via `hx-headers`).
- **Webhooks:** reject anything without a valid HMAC signature.
- **Secrets at rest:** deploy keys, webhook secrets and env vars encrypted with
  AES-256-GCM in the application before they reach MySQL; master key kept outside the
  database (env var or key file with `0600` permissions). Never written to logs.
- **Site isolation:** one Docker network per site, non-root containers, CPU/memory
  limits, `--read-only` root filesystem where possible.
- **MySQL:** dedicated least-privilege user, bound to localhost/private network only.
- **Privacy:** fully self-hosted; no telemetry, no external CDNs (all static assets
  vendored), configurable log retention.

---

## 8. Phases / Milestones

### Phase 1 — MVP
- [ ] Go module, `cmd/autohoster` with `serve` / `executor` / `migrate` subcommands
- [ ] MySQL connection, goose migrations, sqlc setup
- [ ] Login (single admin user, argon2id)
- [ ] Add/edit/delete site (repo URL, branch, Dockerfile runtime, port)
- [ ] Manual deploy: clone/fetch → `docker build` → stop old / start new
- [ ] Deployment history + live log view (SSE)

### Phase 2 — Automatic Deploys
- [ ] Webhook endpoint with HMAC verification (GitHub first)
- [ ] Poller fallback
- [ ] Private repos via per-site deploy keys
- [ ] Encrypted env vars per site

### Phase 3 — Zero Downtime
- [ ] Caddy integration (domains, automatic HTTPS)
- [ ] Health checks + blue-green switch
- [ ] One-click rollback to previous image

### Phase 4 — More Runtimes
- [ ] `compose`, `systemd`, `pm2` adapters
- [ ] Container stats (CPU / memory / network) on dashboard

### Phase 5 — Multi-Host
- [ ] Executor as remote agent (outbound WebSocket/gRPC to server)
- [ ] Assign sites to hosts
- [ ] TOTP 2FA, multiple users

---

## 9. Open Questions

- Git hosts to support: GitHub only, or also GitLab / Gitea?
- Will the dashboard be reachable from the internet (needed for webhooks), or
  LAN/VPN only (polling only)?
- Single server only for now, or multi-host early?
- Do most target repos have a Dockerfile, or should we add auto-detection
  (e.g. Nixpacks) later?
