# AutoHoster — Roadmap

The step-by-step order for building AutoHoster. Each step builds on the ones before it
and ends with a clear **Done when** check, so the project is runnable and tested after
every step.

- Design and reasons: [`PLANNING.md`](PLANNING.md) (§ numbers below point there)
- HTTP routes: [`backend/ROUTES.md`](backend/ROUTES.md)

---

## Overview

```
Phase 1 (MVP)
  0 Project setup ─▶ 1 CLI & config ─▶ 2 Database ─▶ 3 Crypto helpers
        ─▶ 4 Web foundation ─▶ 5 Auth ─▶ 6 Admin accounts ─▶ 7 Settings & ports
        ─▶ 8 Site storage ─▶ 9 Executor & jobs ─▶ 10 Site types & builds
        ─▶ 11 Sites UI ─▶ 12 Files panel ─▶ 13 Monitoring & admin usage
        ─▶ 14 Archive ─▶ 15 Server hardening & backups ─▶ 16 Security review & v0.1.0
Phase 2  Automatic deploys, env vars, graphs, PHP
Phase 3  Zero downtime
Phase 4  More runtimes
Phase 5  Notifications
Phase 6  Multi-host
```

### Decisions needed before / during Phase 1

| Decision | Needed by |
|---|---|
| ~~Go module path~~ → `github.com/mrpants16/autohoster/backend` | Step 0 ✔ |
| ~~Which NAS~~ → doesn't matter: the NAS is already mounted as a folder on the Ubuntu server; AutoHoster only needs `AUTOHOSTER_SITES_ROOT` in `.env` | Step 8 ✔ |
| ~~When an owner deletes their own site~~ → **archived for now** (reversible): no owner, port freed, container and images removed, files and data kept; only admins see it. Change it if you want files removed instead | Step 11 ✔ (confirm) |
| License | Step 16 |

All settings live in one `.env` file for now; [`.env.example`](.env.example) lists
every one of them.

---

## Phase 1 — MVP

### Step 0 — Project setup ✔
**Goal:** an empty project that builds, tests and lints the same way locally and in CI.

- [x] `backend/go.mod` (Go 1.27, toolchain pinned to `go1.27.5`), minimal `cmd/autohoster/main.go`
- [x] Pinned tool versions in the `Makefile`: `golangci-lint` (includes `gosec`),
      `govulncheck`, `templ`, `sqlc`; built into `bin/tools/` with the same Go toolchain.
      goose is used as a library inside `autohoster migrate` (Step 2), so it needs no tool
- [x] `Makefile` targets: `generate`, `build`, `test`, `test-integration`, `lint`, `fmt`,
      `vuln`, `check`, `tools`, `dev-db-up`, `dev-db-down`, `clean`
- [x] Local dev MySQL 8.4 via `deploy/dev/compose.yaml` (dev only, `127.0.0.1` only)
- [x] GitHub Actions (`.github/workflows/ci.yml`): lint, unit tests, `govulncheck`, build
      on every push and pull request, read-only token
- [x] `backend/.golangci.yml` with naming rules (camelCase for unexported, PascalCase
      where Go requires it). The "omit the type" checks are off on purpose, because the
      code writes explicit types (`var count int = 0`)

**Done when:** `make build test lint vuln` passes locally and in CI.
*Status:* `build`, `test` and `lint` pass locally. `vuln` needs `vuln.go.dev`, which the
development sandbox could not reach. It runs in CI.

### Step 1 — CLI & config ✔
**Goal:** the binary knows its subcommands and refuses bad config.

- [x] Subcommands with the standard library `flag` package: `serve`, `executor`,
      `migrate`, `invite create`, `backup`, `version`, `help` (`internal/cli`)
- [x] All settings in one `.env` file (`--env-file`, default `./.env`; `--env-file ""`
      reads only the environment); environment variables override it. Every setting
      is listed in [`.env.example`](.env.example): sites root folder, data root,
      dashboard address, listen addresses, trusted proxies, MySQL (two accounts, TLS),
      master key, Docker proxy, backups, logging
- [x] Validation at startup with clear errors, all problems listed at once: `.env` must not
      be readable by other users (`chmod 600`), unknown names are errors (typo check),
      paths must be absolute, folders must exist, the data root must not be inside the
      sites root, master key must be 32 base64 bytes, each command checks only what it needs
- [x] `log/slog` logging. Secrets use a `Secret` type that never prints its value, and
      are removed from the process environment after loading so `git` and other child
      programs don't inherit them
- [x] Exit codes: `0` ok, `1` error, `2` usage, `78` bad settings (for systemd
      `RestartPreventExitStatus=78`)

**Done when:** each subcommand starts, prints its config summary (no secrets) and exits
cleanly; invalid config fails with a readable message.
*Status:* done. `serve` and `executor` print the summary and wait for Ctrl+C. `migrate`,
`invite create` and `backup` check their settings, then exit with `1` ("not built yet"),
so no script mistakes them for success.

### Step 2 — Database ✔
**Goal:** the full Phase 1 schema, with the MySQL-level protections in place. (§7)

- [x] `autohoster accounts-sql | sudo mysql`: creates the database plus the
      `autohoster_migrate` and `autohoster` accounts (`REQUIRE SSL`), passwords from
      `.env`. Replaces the planned static `accounts.sql`, because the passwords and the
      host part have to come from `.env` (setup steps in `deploy/mysql/README.md`)
- [x] goose migrations (`internal/db/migrations/`, built into the binary): `users`,
      `admins`, `invites`, `sessions`, `settings`, `sites`, `deployments`, `jobs`,
      `deploy_logs`, `site_metrics`, `audit_log`, `CHECK` constraints
- [x] **Changed:** admin rights are a row in an `admins` table instead of a `users.role`
      column with a delete trigger. MySQL (binary logging is on by default) only lets
      `SUPER` accounts create triggers. The runtime account can only read `admins`, and
      its foreign key stops an admin's account from being deleted. Same protection, no `SUPER`
- [x] `autohoster migrate` / `migrate status`: applies migrations, then gives the runtime
      account its per-table grants (`internal/db/grants.go`)
- [x] sqlc queries + generated Go code (`internal/db/store`); DB connection with TLS
      (verify / skip-verify / off), UTC, strict SQL mode, no multi-statements
- [x] Integration test harness (`test/integration`, `make test-integration`): starts a
      throwaway MySQL 8.4 container, one database + accounts per test
- [x] Tests: migrations up, down and up again; every table has a grant; runtime account
      **can't** write `admins`, change the schema, or change/delete `audit_log`;
      deleting an admin fails; `CHECK` constraints; another account's site isn't
      returned; `REQUIRE SSL` refuses unencrypted logins; schema version check

**Done when:** `autohoster migrate` builds the schema from scratch and all DB tests pass.
*Status:* done. The 14 integration tests pass against MySQL 8.4, and the full flow
(`accounts-sql` → `migrate` → `migrate status`) works against the dev MySQL.

### Step 3 — Crypto & security helpers ✔
**Goal:** small, well-tested building blocks used everywhere else. (§9.2, §9.7)

- [x] Master key: loaded from `AUTOHOSTER_MASTER_KEY` in `.env` (Step 1 already refuses a
      `.env` that other users can read, and checks the key is 32 bytes).
      `internal/secrets`: AES-256-GCM, key derived with HKDF-SHA256, and every value
      bound to where it is stored (e.g. `users.totp_secret:42`), so an encrypted value
      copied into another row or column fails to decrypt
- [x] argon2id hash/verify (64 MiB, 3 iterations, 4 threads), PHC format, checked
      against hashes made by an independent library (argon2-cffi). Passwords are NFKC
      normalised; at most 4 hashes run at once (64 MiB each); `DummyVerify` makes
      unknown usernames take as long as known ones; older settings ask for a rehash
- [x] Random tokens (256-bit, base64url) + SHA-256 hashing for sessions, invites, reset links
- [x] TOTP generate/verify (±1 step clock skew), checked against the RFC 6238 test
      vectors. **Changed:** our own ~60 lines instead of `pquerna/otp`, one dependency
      less; it also refuses a code from an already used time step (replay protection)
- [x] Offline common-password list check (Django's list of about 20,000 passwords, embedded,
      BSD-3, see `THIRD_PARTY_NOTICES.md`), plus length 12–128, at least 5 different characters and
      "contains the username" rules; username rules and reserved names

**Done when:** unit tests cover all helpers, including wrong-key and tampered-data cases.

### Step 4 — Web foundation ✔
**Goal:** a styled, hardened empty dashboard. (§4.0, §9.3)

- [x] chi router, two listeners (dashboard + webhook port, webhook returns 404 for now),
      graceful shutdown. `serve` connects to MySQL first and refuses to start until
      `autohoster migrate` has run
- [x] Middleware: security headers + strict CSP, body size limits (64 KiB), timeouts,
      panic recovery (stack trace to the log only), request logging (path without the
      query string, which can hold tokens), rate limiter (per IP, IPv6 per /64),
      CSRF token + `Origin` + `Sec-Fetch-Site` check
- [x] templ setup, base layout (top bar), generic error pages (htmx requests get a fragment)
- [x] Static files embedded with content-hashed names; vendored `htmx.min.js` 2.0.11 and
      `htmx-sse.js` 2.2.4 (from npm, checked against npm's SHA-512, 0BSD)
- [x] HTMX config for CSP (`allowEval: false`, `includeIndicatorStyles: false`, …) and
      `historyCacheSize: 0`, so htmx doesn't copy pages into the browser's localStorage
- [x] `tokens.css` + `app.css` (every value a CSS variable) + the CSS lint test, which also
      refuses `@import`, `url()` and `@font-face` (nothing is loaded from elsewhere)
- [x] Trusted-proxy handling for client IPs (`X-Forwarded-For` read right to left)
- [x] `GET /healthz` (this machine only, not through a proxy): `ok`, `db` or `nas`

**Done when:** the empty layout renders, header/CSP/CSRF tests pass and the CSS lint test passes.

### Step 5 — Authentication ✔
**Goal:** people can join with an invite and log in with 2FA. (§4.5, §9.2)

- [x] `autohoster invite create` (CLI) for the first account, plus
      `autohoster reset create --username NAME` for recovery (works for admins too)
- [x] Register via invite: form, live username check, password rules, 2FA enrollment
      (QR code as server-rendered SVG, dark-on-light in both themes), invite used up on success
- [x] Login + 2FA step, lockout (wrong codes count too) and rate limits (per IP and per
      username), generic errors (`auth.DummyVerify` for unknown usernames)
- [x] Migration `00004_auth`: `users.totp_last_step` (replay protection, updated atomically),
      `users.pending_totp_secret`, `sessions.public_id` / `reauth_at`, table `auth_flows`
      for half-finished logins, sign-ups and resets
- [x] Sessions in MySQL (`__Host-session`), ID rotation, idle/absolute timeouts, logout;
      CSRF tokens bound to the session; cleanup every 5 minutes
- [x] Re-auth (`POST /reauth`, 5-minute window) for sensitive actions
- [x] Reset links (password + 2FA), `/reset` flow
- [x] My account page: change password, reset 2FA, sessions, log out everywhere
- [x] Audit log writer + `GET /audit` (own entries; admins also see account-level events)
- [x] `Referrer-Policy: same-origin` (with `no-referrer` browsers send `Origin: null` on
      form posts, which the CSRF check refuses; found in the browser test)
- [ ] **Manual step (yours):** make the first account admin with SQL (`INSERT INTO admins …`,
      see `deploy/mysql/README.md`)

**Done when:** invite → register → 2FA → login → logout works end to end; tests cover
lockout, expired invites, session timeout, CSRF and reset links.

### Step 6 — Admin: accounts & invites ✔
**Goal:** admins can invite people and manage accounts. (§4.5)

- [x] Role check middleware (non-admins and visitors get `404`; the role is read from
      MySQL on every request, so removing it takes effect at once)
- [x] Accounts page: invite list (create with re-auth, link shown once; revoke), account
      list with filters (all / limit 0 — waiting / disabled)
- [x] User profile: site limit, **Block new sites**, reset link, disable / enable, plus
      the usage table (name, port, status, data size, uptime, restarts; CPU, memory and
      network fill in with the monitor step). Destructive actions need a confirm box
- [x] Admin accounts show no actions, and every action on them is `404` (checked in SQL too)
- [x] `authz.LoadOwnSite` + `Server.loadOwnSite`, and the cross-account tests: every
      `{siteID}` route is walked and must answer another account's site exactly like a
      missing one (used from Step 11 on); every `/admin` route is walked for the 404 test

**Done when:** an admin can invite, set limits, block, reset and disable users; a
non-admin gets 404 on every `/admin` route (tested).

### Step 7 — Settings & ports ✔
**Goal:** the port range exists and ports are handed out safely. (§4.4)

- [x] Settings page: port range with validation and used/free counts (admins only,
      changes need re-auth and are audited)
- [x] Port assignment inside one transaction (lowest free, deny-list, `UNIQUE` guard):
      `ports.Service.Assign` locks the settings row; the deny-list holds 22, 80, 443,
      3306, 2375/2376 plus the dashboard, webhook, MySQL and Docker API ports from `.env`
- [x] Shrinking the range: list affected sites (name, port, owner) + reassign in one
      transaction; running sites get a `restart` job (the executor runs it from Step 9),
      owners see the move in their audit log
- [x] Concurrency test: 40 parallel site creations for 30 free ports: every port once,
      10 clean "no free ports" refusals; two requests for the same port: one wins

**Done when:** port assignment tests pass, including the concurrency test.

### Step 8 — Site storage ✔ (code; the server setup is yours)
**Goal:** safe access to the site folders and the persistent data folders. (§3, §3.1)

The NAS is already mounted as a folder on the Ubuntu server, so the type of NAS doesn't
matter. AutoHoster only sees `AUTOHOSTER_SITES_ROOT` from `.env`.

- [ ] **Server setup (manual, on your server):** follow
      [`deploy/storage/README.md`](deploy/storage/README.md): marker file on the share,
      write access for the `autohoster` user, data folder, `RequiresMountsFor`
- [x] `sitefs`: folder name rules, path containment, marker-file mount check before every
      operation, site folders that are symlinks refused
- [x] `os.Root`-based file helpers (used by builds and the Files panel): path rules of
      §9.9, atomic `WriteFile` with a size limit, `List` without following symlinks,
      `Remove`, `MkdirAll`, read-only `FS` for build contexts
- [x] `sitedata`: create `/var/lib/autohoster/data/<siteId>/` (`0700`), measure size
      (regular files only, symlinks not followed)

**Done when:** tests show paths can't escape `SITES_ROOT` (including `..` and symlinks)
and jobs refuse to run when the NAS isn't mounted.

### Step 9 — Executor & job queue ✔ (code; the Docker setup is yours)
**Goal:** the server queues work and the executor does it. (§2)

- [x] Job claiming with `FOR UPDATE SKIP LOCKED`, one running job per site, retries
      (a site's jobs run in order; MySQL itself refuses a second running job of a
      site through a unique `running_site_id`; up to 3 attempts with a growing delay,
      `Permanent` errors fail at once; leases renewed while a job runs, jobs of a dead
      executor are taken over when the lease runs out)
- [x] Executor main loop, graceful shutdown, executor ID (`host-pid-random`; on a stop
      signal no new jobs, running ones get 60 s, the rest go back to the queue
      without counting the attempt)
- [x] Docker client through **docker-socket-proxy** (only allowed API calls): own
      client `internal/dockerapi` with an exact allow-list, never a privileged
      container; proxy config in [`deploy/docker/`](deploy/docker/README.md)
- [x] Job types wired up (`deploy`, `rebuild`, `check`, `start`, `stop`, `restart`),
      with the real pipeline from Step 10
- [ ] **On your server:** install Docker, start docker-socket-proxy
      ([`deploy/docker/README.md`](deploy/docker/README.md))

**Done when:** a job queued by the server is picked up, run and marked done by the
executor; two executors never run the same job (tested: 3 executors × 4 workers,
200 jobs on 10 sites, each runs once, in order, never two of one site at once).

### Step 10 — Site types & builds ✔
**Goal:** every Phase 1 site type builds and runs securely. (§5, §6.1, §9.5, §9.6)

- [x] `gitops`: hardened `git clone` / `fetch` / `reset --hard` (no shell, only https
      and ssh, no hooks, no credential helpers, no redirects, the remote URL always
      from the database, timeouts). SSH repositories need deploy keys (Phase 2); until
      then only public `https://` repositories can be used
- [x] Dockerfile templates: Static, Python — Gunicorn, Python — Uvicorn, Node.js;
      plus Custom Dockerfile (base images pinned by digest: Python 3.12–3.15,
      Node.js 22/24/26, nginx 1.30)
- [x] Type settings validation (app entry regex, safe command characters, exec form)
- [x] Build context streamed as tar with `.autohoster-dockerfile` injected; image tag
      `site-{id}:{sha}` / `site-{id}:local-<time>`
- [x] Container run options: non-root, `cap-drop=ALL`, `no-new-privileges`,
      CPU/memory/PID limits (from `.env`), own network, port published, `/data`
      mounted, read-only root where possible
- [x] Health check after start; deployment record + build log lines; a failed
      build or health check keeps the previous container running

**Done when:** an integration test deploys a sample app of each type from a test repo
and from a plain folder, and each answers on its port. ✔ (`TestEverySiteTypeDeploys`,
`TestUpdatesAndControls`: also check-for-update, failed builds, rollback on a failed
health check, stop/start/restart, port change, missing NAS mount)

### Step 11 — Sites UI ✔
**Goal:** users can host and run sites from the dashboard. (§4.1–§4.3, ROUTES §2–§3)

- [x] Site list + 5 s row refresh, summary bar, sort/filter (CPU, memory and network
      columns show "—" until the monitor, Step 13)
- [x] Host a new site: form, site type dropdown + type fields, live checks (incl.
      `git ls-remote`), full check with `confirmToken` (bound to exactly the checked
      values, 10 min), create transaction (account row and port range locked: limit,
      block, name, folder, port), folder made last, first deploy queued
- [x] Site page: info block, status polling, Check for update / Rebuild / Start / Stop /
      Restart (one job at a time, refused with 409 while one waits), View Dockerfile,
      activity
- [x] Deployments table + build log (stored and SSE live)
- [ ] Live container log (SSE) → moved to Step 13: `serve` never talks to Docker, so the
      container's output has to come through the executor/monitor
- [x] Edit site (port change → restart, type or settings change → rebuild, repository or
      branch change → password again + deploy)
- [x] Delete site: archived (see the decision above), `remove` job takes away container,
      network and images; files, data folder and folder name stay
- [x] Cross-account tests: every `/sites/{siteId}…` route returns 404 for another
      account (user **and** admin), identical to a missing site (16 routes)

Also decided here: **admins have no site limit** (their own account can't be changed
from the dashboard, so the first admin could otherwise never host a site).

Not possible yet: adding a repository to a site without one, or removing it (needs the
folder to be emptied first: Phase 2 with the files panel); private repositories (deploy
keys, Phase 2).

**Done when:** a user can create a Git site and a no-repo site, update, start, stop,
restart and delete them; all cross-account tests pass. ✔ (`TestHostAndManageSites`,
`TestSiteRoutesAre404ForOtherAccounts`, `TestRemoveArchivedSite`)

### Step 12 — Files panel ✔
**Goal:** upload sites without Git. (§4.2.1, §9.9)

- [x] File map table (names + last uploaded, folders first, contents indented,
      1 000 rows per page; links shown as "→ (link)", never followed)
- [x] Upload folder / files: streamed multipart into a staging folder, Merge and Replace
      all, strip the top folder, Rebuild after upload, progress bar (`app.js`)
- [x] Delete file / folder with confirmation ("Delete folder css/ and its 12 files?")
- [x] Limits (per file, per upload, file count, free space on the NAS), all in `.env`
      (`AUTOHOSTER_UPLOAD_*`), checked in the browser first and always on the server
- [x] "Files changed since last build" banner with a Rebuild button
- [x] Tests: traversal attempts, symlinks, oversized uploads, XSS file names, failed
      Replace all leaves old files intact, CSRF, sites with a repository refused

Also decided here: **Merge is all-or-nothing too.** Both modes stage the whole upload
first, so a refused file (bad name, too large, file/folder clash) means nothing at all
is changed. Uploads and deletes are refused (`409`) while a build of the site runs, and
one upload or delete per site runs at a time.

Left for later: `.zip` upload (Phase 2); after a server crash in the middle of a Replace
all, the old files stay in a hidden `.autohoster-old-…` folder in the site folder
(never deleted automatically, an admin recovers or removes it by hand).

**Done when:** all upload/delete tests pass and a no-repo site can be fully managed
through the browser. ✔ (`TestFilesPanel`, `internal/sitefs` upload tests, checked in
Chromium)

### Step 13 — Monitoring & admin usage ✔
**Goal:** status and usage numbers for owners and admins. (§4.5)

- [x] Status monitor (`internal/monitor`, runs in the executor): container state + one
      HTTP health check per site → `sites.status`, uptime from the container's start
      time, restarts from Docker's restart count; a site with a running job is left to
      the pipeline, a stale "deploying" is fixed
- [x] Metrics sampler every 15 s (`AUTOHOSTER_MONITOR_INTERVAL_SEC`): CPU, memory,
      network (Gbps) between two readings, data folder size every 5 min, restarts;
      newest numbers on the site row, samples in `site_metrics`; retention cleanup
      hourly (`AUTOHOSTER_METRICS_RETENTION_DAYS`, default 7)
- [x] Usage tiles on the site page with SVG sparklines (1 h / 24 h / 7 d), CPU, memory
      and network in the site list (sortable by CPU and memory)
- [x] Admin profile: usage table (names, ports, status, numbers only) with ⚠ markers
      (down, CPU or memory ≥ 90 % of the limit, 3+ restarts), refreshed every 5 s
- [x] Admin Start / Stop / Restart of other users' sites, `stopped_by_admin`, owner
      sees it in activity (source "admin", never the admin's name or address)
- [x] Live container log on the site page (SSE): the executor follows the container's
      output, `serve` relays it from MySQL (it never talks to Docker itself)
- [x] Polling pauses while the browser tab is hidden (`app.js`)

Also decided here:
- **The live log is followed only while the owner has the site page open** (a
  `log_watches` row the stream refreshes). Lines are deleted 5 minutes after nobody
  watches and after an hour at the latest, at most 5 000 per site and 100 per second
  (more are counted as skipped). Nothing of a site's output is kept otherwise.
- Numbers older than 2 minutes are not shown (the executor may be down).
- CPU is shown like `docker stats`: 100 % = one core, next to the container's limit.
- Start and Restart (owner or admin) clear `stopped_by_admin`; only an admin's Stop sets
  it. Admin accounts' sites can't be controlled from a profile (`404`).

**Done when:** usage updates live; admin routes return only the allowed fields
(tested). ✔ (`TestUsageForOwnersAndAdmins`, `TestContainerLogStream`,
`TestMonitorAndLiveLog` against real containers, `TestAdminUsageHasOnlyAllowedFields`,
checked in Chromium)

### Step 14 — Account deletion & archive ✔
**Goal:** deleting an account never deletes files. (§4.5)

- [x] Delete account (admin + re-authentication + typed username): in one transaction
      its sites are archived (`owner_id = NULL`, port released, folder name reserved,
      a `remove` job each for container, network and images), then the user is removed
      (sessions end with it). Admin accounts can't be deleted (`404`)
- [x] Archived sites page `/admin/archived` (sites of deleted accounts and sites their
      owner deleted): name, former owner, type, archive date only
- [x] Transfer an archived site to another account: the rules of creating a site
      (active, not blocked, under the limit; admins have no limit), no name clash, a free
      port, starts stopped. Refused while its `remove` job hasn't run
- [x] Start / Restart of a site that was never built (new, or transferred) queues its
      build instead (deploy for sites with a repository, rebuild for the others)

Also decided here:
- **A transfer wipes the former owner's history:** deployments with their build logs,
  jobs, usage samples and container log lines are deleted, so the new owner can't read
  them; the old activity stays under the former owner and isn't shown. The site's
  **files and data folder go with it** (the admin page says so).
- The new owner sees `site_receive` from "admin" in the site's activity, never the
  former owner's name; the admin's own log has `site_transfer` (from, to, port) and
  `account_delete` (username, number of sites).
- The deleted account's own audit entries stay (the log is append-only); a retention
  for the audit log is still open (§11).

**Done when:** deleting a user keeps every site folder and data folder untouched
(tested) and an archived site can be transferred and started by its new owner. ✔
(`TestDeleteAccountArchivesAndTransfer`, `TestArchiveKeepsFilesAndTransferredSiteStarts`
against real containers)

### Step 15 — Server hardening & backups ✔ (two checks on your server left)
**Goal:** the real server is locked down and backed up. (§9.1, §9.10, §3.2)
Guide: [`deploy/README.md`](deploy/README.md)

- [x] Docker `userns-remap`: [`deploy/docker/daemon.json`](deploy/docker/daemon.json)
      (with `no-new-privileges`, `icc: false`, log limits) and how to check it
- [x] Egress firewall: site **and build** containers can't reach the dashboard,
      MySQL, the socket proxy, SSH, the NAS/LAN or each other; the internet and DNS to
      your resolvers still work. Sites run on `ahs-<id>` networks and builds on
      `autohoster-build`, whose bridge interfaces are named `ahs-…`, so one rule set
      ([`deploy/firewall/autohoster.nft`](deploy/firewall/autohoster.nft)) matches them all
- [x] Host firewall: site ports only from your reverse proxy, dashboard only from
      LAN/VPN, MySQL and the Docker API only from this machine
- [x] Dashboard TLS: `AUTOHOSTER_TLS_CERT_FILE` / `AUTOHOSTER_TLS_KEY_FILE` (TLS 1.2+,
      renewed certificate picked up without a restart), or behind your proxy with
      `AUTOHOSTER_TRUSTED_PROXIES`; `serve` warns about plain HTTP on a network address
- [x] systemd units in `deploy/systemd/`: serve, executor, backup + timer, and the
      firewall (loaded before Docker); hardened, checked with `systemd-analyze verify`
- [x] `autohoster backup`: consistent MySQL dump + persistent data (owners, modes,
      links), each gzip + `age` to a public key, manifest with SHA-256, written under a
      hidden name and renamed when complete, `AUTOHOSTER_BACKUP_KEEP` newest kept.
      `autohoster backup check` reads a backup with the key without changing anything
- [x] `autohoster restore`: only into an empty database and data folder; checksums,
      decrypt, load, newer migrations and grants. Written procedure in
      [`deploy/README.md` §9](deploy/README.md#9-restore)
- [ ] **You:** test the restore once on a spare machine/VM (procedure §9, fill in the
      table at its end)
- [ ] **You:** run `deploy/firewall/verify.sh` on the real server with your dashboard,
      NAS and router addresses

Also decided here:
- **A separate nftables table instead of `DOCKER-USER`:** it only drops, runs just
  before Docker's chains, survives Docker restarts, works with Docker's newer
  nftables backend (which has no `DOCKER-USER`) and can't lock you out of SSH.
- **Database dump in Go, not `mysqldump`:** one consistent snapshot with the runtime
  account (it may read every table), every string as a hex literal (no quoting bugs,
  no value can end a statement), so the server needs no MySQL client tools.
- **Backups are signed:** age keeps them secret, but the public key isn't, so anyone
  who can write to the NAS could make a backup of their own. `manifest.json` carries an
  HMAC with a key derived from `AUTOHOSTER_MASTER_KEY`; `restore` and `backup check`
  refuse backups it doesn't match.
- **Post-quantum age keys** (`age1pq1…`, age 1.4's default) are recommended for
  backups kept for years; classic `age1…` keys still work and log a warning.
- **The master key is never in a backup:** it is kept with the backup key and a copy
  of `.env`, offline. Images and containers aren't backed up either: after a restore,
  each site is deployed (or rebuilt) once, and Start says so until then.
- **The backup reads site data with `CAP_DAC_READ_SEARCH` only** (files belong to the
  containers' remapped users); the restore runs as root to give them back their owners.

**Done when:** a restore from backup brings back accounts, sites and data; firewall
rules are verified from inside a test container. ✔ in tests, your server left:
`TestBackupAndRestore` backs up a real database and data folder and restores them
into new ones (same tables, rows, AUTO_INCREMENT counters, file owners, modes and
links; the runtime login works). `deploy/firewall/verify.sh` passed from a container
with the rules loaded (and caught every leak without them).

### Step 16 — Security review & first release ✔ (license and tag left)
**Goal:** v0.1.0 that you can trust.
Results: [`SECURITY.md`](SECURITY.md)

- [x] Every route in `ROUTES.md` has a test for access level and cross-account 404:
      `TestRoutesDocMatchesRouter` fails when `ROUTES.md` and the router differ (a new
      route must be documented, with an access level, before the tests pass);
      `TestEveryRouteHasItsAccessLevel` walks every documented route as an anonymous
      visitor, a user and an admin; `TestOtherAccountsIDsAre404` covers the ids that
      aren't site ids (deployments, sessions, a site under the wrong account)
- [x] `gosec` clean (in `make lint`), every `#nosec` reviewed; dependencies reviewed
      (15 modules in the binary, all up to date, BSD / MIT / MPL-2.0)
- [x] `govulncheck` (`make vuln`): no vulnerabilities found (2027-01-01)
- [x] Short threat model (outsider, malicious invited user, stolen admin login) in
      [`SECURITY.md`](SECURITY.md), with what remains and what to do after a stolen
      admin login
- [x] Manual checks: CSRF, XSS (file names, invite labels, build and container logs),
      path traversal, upload limits, rate limits, session handling, CSP violations in
      the browser console: all passed in Chromium against a real instance (the table
      in `SECURITY.md`)
- [x] Installation guide in `README.md`
- [ ] **You:** choose the license
- [ ] Tag `v0.1.0`: after the license and the two server checks of Step 15

**Done when:** all checks pass and AutoHoster runs your first real sites.

---

## Phase 2 — Automatic deploys & more ✔

- [x] Webhook listener `POST /hooks/{siteId}` with HMAC verification (`internal/webhook`):
      GitHub, Gitea and Forgejo; the secret is made on the site's *Automatic deploys*
      page and shown once
- [x] Poller fallback (`internal/poller`, runs in the executor): `git ls-remote` every
      minute, 5 minutes (default), 15 minutes or hour per site, or never
- [x] Private repos: per-site deploy keys (Ed25519). Made on the *Host a site* form before
      the site exists, replaced on the *Automatic deploys* page. Host keys are always
      checked: GitHub, GitLab and Bitbucket are built in
      (`internal/gitops/known_hosts`), others go in `AUTOHOSTER_GIT_KNOWN_HOSTS_FILE`
- [x] Encrypted env vars per site (names only in UI, behind re-authentication)
- [x] Sparkline graphs (1 h / 24 h / 7 d): already done in Step 13
- [x] PHP site type (Apache, PHP 8.3–8.6, optional `composer install`)
- [x] Suggest a site type from the repo contents (button on the form)
- [x] Admin default resource limits (CPU, memory, PIDs, data size warning) on the
      Settings page; they replace the `.env` values

Decided here:
- **A commit is tried once by itself.** The poller skips a commit that a deploy already
  tried, so a commit that doesn't build isn't rebuilt every few minutes. A push,
  *Redeliver* on GitHub, or **Check for update** tries again.
- **A stopped site stays stopped:** pushes and polls don't start it.
- **Sites that had automatic deploys ticked** before this phase (it did nothing then) get
  the 5-minute interval with the migration.
- **Variables reach the container, never the build,** so they can't end up in an image
  layer or a build log. The container is recreated at the next restart.
- **A transferred site loses its secrets** (variables, deploy key, webhook secret): they
  belonged to the former owner.

Left for later: `.zip` upload; GitLab's and Bitbucket's own webhook formats (their sites
are polled).

## Phase 3 — Zero downtime ✔

- [x] Built-in port proxy per site: `autohoster proxy` (`internal/portproxy`), a process
      of its own, owns the public ports; containers listen on loopback addresses only
- [x] Blue-green deploy: start new, health check, switch, let running requests finish
      (up to 30 s), stop old. The same when limits or variables changed
- [x] One-click rollback to a kept image (the newest 3 healthy deployments)

Decided here:
- **HTTP, not raw TCP:** the proxy switches per request, so a reverse proxy's open
  connections move to the new version too. WebSockets and event streams work; cleartext
  HTTP/2 (gRPC) and other protocols don't.
- **Routes go through MySQL** (`proxy_routes`), like the jobs. The proxy keeps its routes
  when MySQL stops answering, but needs MySQL to start.
- **Two containers run for a moment** during a switch: up to twice the site's memory, and
  both use the same `/data`.
- **A rollback changes the code only.** Data, variables, limits and type settings stay as
  they are now. The poller leaves a rolled-back site alone until there is a new commit.
- **Restart still restarts the container in place** (a short gap) unless its limits or
  variables changed. A port change moves the port without a restart.
- **Containers from before this phase** keep their own port until the site's next deploy,
  start or restart, which has one short gap.

**Done when:** visitors see no error during a deploy. ✔ `TestDeploysWithoutDowntime`:
about 6 000 requests during an update, a failed update, a limits change and a rollback,
none failed. **You:** install the new unit and firewall file on the server
([`deploy/README.md`](deploy/README.md) §5 and §7, "Updating to the port proxy").

## Phase 4 — More runtimes

- [ ] Docker Compose site type (admins only, compose file validation)
- [ ] Optional "run on host" (systemd / PM2) for Python and Node.js
- [ ] More site types as templates (Go, Ruby, Java, .NET)

## Phase 5 — Notifications

- [ ] Per-user settings: e-mail and/or Discord, chosen events
- [ ] SMTP settings for admins, Discord webhook per user (encrypted)
- [ ] Notification queue with rate limiting

## Phase 6 — Multi-host

- [ ] Executor as a remote agent (outbound connection, mutual TLS)
- [ ] Assign sites to hosts
- [ ] Optional gVisor runtime for user sites

## Later / to discuss

- Databases for hosted sites (MySQL / Postgres / Redis per site?)
- API tokens for deploying from CI
- Per-user disk quotas (the data folder has no quota yet, see `SECURITY.md`)
- An allow-list of git hosts (`AUTOHOSTER_GIT_ALLOWED_HOSTS`?): the repository check
  runs `git ls-remote` on the server, so a user can probe whether something answers
  at an address on your LAN (`SECURITY.md`, threat 2)
- Users deleting their own account / exporting their data
- **Interface language per user.** Each account chooses its language on *My account*;
  the choice is stored in the database (e.g. `users.ui_language`, `en` by default) so it
  follows the account to every device. Languages: English plus **French, German and
  Spanish**, each covering **at least 90 %** of the frontend text (pages, buttons, form
  hints, error and validation messages). Notes for later: translations as message
  catalogs built into the binary (no external translation service, no CDN); the page's
  `lang` attribute set to match; a test that counts untranslated texts per language and
  fails below 90 %; audit log actions and log output stay untranslated
