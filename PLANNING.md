# AutoHoster — Planning

AutoHoster is a self-hosted web dashboard that deploys and manages other websites.
You give it a Git repository; it pulls the code, builds it, and (re)starts the site —
as a Docker container or as a process managed by systemd/PM2 — automatically whenever
the repository changes.

**Design goals:** a clean, data-dense dashboard (Portainer-style) and security as a
first-class requirement, not an afterthought. Multiple accounts: people register
through an admin's invite link, start with a site limit of 0 until an admin raises it,
and each account sees and manages only its own sites.

---

## 1. Tech Stack (decided)

| Layer | Choice | Notes |
|---|---|---|
| Backend | **Go 1.27+** | Control plane (HTTP server) + executor (deploy worker). `os.Root` needs 1.24+; 1.27 is a release that still gets security fixes. The toolchain is pinned in `backend/go.mod` |
| Database | **MySQL 8.0+** | 8.0+ needed for `SELECT … FOR UPDATE SKIP LOCKED` (job queue) |
| Frontend | **HTMX** | Server-rendered HTML from Go, no SPA |
| Templates | `templ` (typed Go templates) | Fallback: standard `html/template` |
| Styling | Own small CSS, no framework | Clean, compact, data-dense tables; light/dark via `prefers-color-scheme`; **every value is a CSS variable** (§4.0) |
| Charts | Server-rendered inline SVG sparklines (Go) | No JS chart library |
| Docker control | Official Go SDK `github.com/docker/docker/client` | Talks to `/var/run/docker.sock` |
| Compose | `docker compose` CLI via `os/exec` | Compose v2 Go library possible later; its API is not stable |
| Domains / HTTPS for sites | **Out of scope:** handled by the owner's own reverse proxy | AutoHoster only serves each site on its assigned port |
| Zero-downtime switching | Built-in Go port proxy (`net/http/httputil`), Phase 3 | No Caddy/Traefik dependency |

**No Node / npm toolchain.** HTMX (and any extra JS such as xterm.js) is vendored as
static files and embedded into the Go binary with `go:embed`.

### Go libraries (proposed)

| Purpose | Library |
|---|---|
| HTTP router | `github.com/go-chi/chi/v5` |
| MySQL driver | `github.com/go-sql-driver/mysql` (DSN with `parseTime=true`, TLS) |
| Queries | `sqlc` (generates typed Go from SQL; prepared statements only) |
| Migrations | `github.com/pressly/goose/v3` |
| Templates | `github.com/a-h/templ` (auto-escaping) |
| Password hashing | `golang.org/x/crypto/argon2` (argon2id) |
| TOTP 2FA | `github.com/pquerna/otp` |
| Rate limiting | `golang.org/x/time/rate` |
| Config | One `.env` file (all settings, listed in `.env.example`); environment variables override it |
| Logging | `log/slog` (standard library) |

---

## 2. Architecture

```
 ┌──────────────┐   webhook / poll   ┌──────────────────────────────┐
 │ Git host     │ ─────────────────▶ │  autohoster server (Go)      │
 │ (GitHub etc.)│                    │  - HTMX dashboard            │
 └──────────────┘                    │  - webhook receiver          │
                                     │  - poller                    │
                                     └──────────────┬───────────────┘
                                                    │ enqueue job / read status
                                             ┌──────▼──────┐
                                             │   MySQL     │  sites, deployments, jobs,
                                             └──────┬──────┘  logs, metrics, audit log
                                                    │ claim job (SKIP LOCKED) / write status
                                     ┌──────────────▼───────────────┐
                                     │  autohoster executor (Go)    │  only process with docker.sock
                                     │  - git fetch → build → run   │
                                     │  - start / stop / restart    │
                                     │  - status + metrics sampler  │
                                     └──────────────┬───────────────┘
                     ┌──────────────────────────────┼─────────────────────────┐
               Docker containers              systemd / PM2          port proxy (Phase 3)
```

### Deployment topology

```
 Internet ──▶ owner's reverse proxy ──▶ AutoHoster machine ──NFS──▶ NAS
             (domains + HTTPS,           - autohoster serve           hosted/this
              not part of AutoHoster)    - autohoster executor        hosted/that
                     │                   - MySQL (local disk)         hosted/...
                     └─ site.example ──▶ - Docker (local disk)
                        → :8100          - sites on ports 8100–8199
```

- AutoHoster runs on its **own machine**, separate from the NAS.
- Site source folders live on the NAS, mounted on the AutoHoster machine (see §3).
- Each site is reachable on `http://<autohoster-machine>:<port>`. Domain names and HTTPS
  certificates are configured by the owner in their own reverse proxy, which forwards
  each domain to the site's port. AutoHoster does not manage domains.

- **Server** and **executor** are two processes (same binary, two subcommands:
  `autohoster serve`, `autohoster executor`).
- The web-facing server **never** touches the Docker socket. Every button in the UI
  only inserts a job; the executor performs it.
- The executor also samples status and resource metrics and writes them to MySQL; the
  server only reads them.
- Later the executor becomes a remote **agent** for multi-host support by swapping the
  transport.

---

## 3. Site Storage Layout (NAS)

All sites live side by side in one root folder on the NAS:

```
<SITES_ROOT>/                 e.g. /mnt/nas/hosted
├── this/                     ← git working copy of site "this"
├── that/                     ← git working copy of site "that"
└── blog/
```

- `SITES_ROOT` is set in `.env` (`AUTOHOSTER_SITES_ROOT`). It can be any folder on the
  server; here it is the NAS share that is already mounted on the Ubuntu server.
- A site's folder is `SITES_ROOT/<folder_name>`. `folder_name` defaults to a slug of
  the site name and must match `^[a-z0-9][a-z0-9-]{0,62}$` (no `/`, no `..`), so it can
  never escape `SITES_ROOT`. The resolved path is additionally checked with
  `filepath.Rel` before use.
- The folder **is** the git checkout. Docker builds from it; compose/systemd/PM2 run
  from it.
- Updates use `git fetch` + `git reset --hard origin/<branch>`. `git clean` is **not**
  run, so untracked local files (e.g. `.env`) survive updates. Data a site writes at
  runtime belongs in its **persistent data folder** (§3.1), not in the site folder.
- AutoHoster's own data (deploy keys, logs, metrics) is never written into site folders.

**NAS mount (AutoHoster runs on a separate machine)**
- The NAS share is already mounted as a folder on the Ubuntu server, so the type of NAS
  doesn't matter to AutoHoster. If it is ever remounted, **NFSv4** works better than SMB,
  because SMB mangles the file modes and symlinks that git and builds rely on.
- AutoHoster's systemd units use `RequiresMountsFor=/mnt/nas/hosted`, so they don't start
  without the share.
- **Mount check before every job:** `SITES_ROOT` must contain a marker file
  `.autohoster-root`. If it is missing (share not mounted), the job fails instead of
  silently cloning into the empty local mount-point folder.
- Map UID/GID so the executor user owns the site folders on the NAS.
- Only the **source checkouts** live on the NAS. Docker's data directory
  (`/var/lib/docker`: images, layers, volumes) and MySQL's data directory stay on the
  AutoHoster machine's **local disk**. Docker's storage driver doesn't support NFS, and
  databases on network shares risk corruption.
- Docker builds read the build context over the network, so builds are a bit slower.
  `.dockerignore` in site repos helps.
- If the share drops mid-deploy, the job fails and the running site keeps running (its
  image is already on local disk).

**NAS security**
- NFS export restricted to the AutoHoster machine's IP only, `root_squash` on,
  read-write only for the `hosted` share, nothing else exported to it.
- NFS traffic is unencrypted by default: keep it on a trusted LAN/VLAN, or use NFSv4
  with Kerberos (`sec=krb5p`) for encryption and authentication.

### 3.1 Persistent site data (on the AutoHoster server)

Data a site writes while running (SQLite files, user uploads, caches, generated files)
must survive git pulls, rebuilds, restarts and updates. It lives on the **AutoHoster
server's local disk**, not on the NAS and not in the git checkout:

```
/var/lib/autohoster/data/
├── 12/        ← persistent data of site id 12, mounted into its container at /data
├── 13/
└── ...
```

- Every site gets its own folder `/var/lib/autohoster/data/<siteId>/`, created on the
  first deploy and **bind-mounted** into the container at `/data` (mount path
  changeable under Advanced). The site's code writes there.
- A git pull, rebuild, restart, rollback, site type change or upload "Replace all" never
  touches it. Only the site folder on the NAS is updated.
- Named by site id, not folder name, so it can't collide or be guessed from names.
- Folder mode `0700`, owned by the site container's (user-namespace-remapped) user.
  One site's container can never mount another site's data folder.
- **Size:** shown to the owner (site page) and to admins (usage only, §4.5). A per-site
  size limit can be added later (e.g. XFS project quotas); for now the size is shown and
  a warning appears above a threshold set by the admin.
- **Nobody browses it in the UI**: not the owner, not admins. The owner's app reads and
  writes it; AutoHoster only measures its size.
- When a site is **archived** (owner account deleted), its data folder is kept untouched.
- Static sites usually don't need it, but get one anyway (empty, 0 B) for consistency.

### 3.2 Backups

| What | Where it lives | Backed up by |
|---|---|---|
| Site folders (git checkouts, uploaded files) | NAS `hosted/` | **NAS automatic snapshots** |
| Persistent site data | AutoHoster server `/var/lib/autohoster/data/` | Nightly copy to the NAS (below), then NAS snapshots |
| AutoHoster's MySQL database | AutoHoster server | Nightly encrypted dump to the NAS, then NAS snapshots |
| Encryption master key | AutoHoster server (`0600` key file) | Kept **separately** from the database backups (e.g. offline / password manager) |
| Docker images | AutoHoster server | Not backed up: rebuilt from the site folder |

- Persistent data and the database are **not** on the NAS, so the NAS snapshots don't
  cover them on their own. A nightly job (`autohoster backup`, run by a systemd timer)
  copies them to a separate NAS share (e.g. `backups/autohoster/`), encrypted with
  `age` before they leave the server. The NAS then snapshots that share too.
- Restore procedure to be written and tested once Phase 1 works.

---

## 4. Dashboard UI

Portainer-style: clean, compact, lots of information at a glance. Server-rendered,
works without JavaScript for reading; HTMX adds live refresh and buttons.

**Visual rules**
- Dense tables, small consistent font, monospace for SHAs, ports, paths, IDs.
- Status shown as coloured pill **plus text** (not colour alone).
- Times shown relative ("3 min ago") with the absolute UTC time in a `title` tooltip.
- Light and dark theme follow the OS setting.
- Network throughput displayed in **Gbps**.

### 4.0 CSS rules — everything is a variable

**Rule:** every colour, border, radius, spacing, font, size, shadow, transition and
z-index value in the dashboard's CSS is a **CSS custom property (variable)**, even if
it is used only once. Style rules never contain literal values.

**Files**
- `backend/internal/web/static/tokens.css` holds **only** variables (`:root` plus the dark-theme
  override). It is the only file allowed to contain literal values.
- `backend/internal/web/static/app.css` holds all rules and may use **only** `var(--…)`, plus
  keywords that aren't design values (`0`, `none`, `auto`, `inherit`, `100%`, …).

**Naming:** custom properties use camelCase grouped by prefix, e.g. `--colorStatusUp`,
`--borderTable`, `--radiusSmall`, `--spaceM`, `--fontSizeSmall`. Composite variables
are built from smaller ones.

```css
/* tokens.css */
:root {
  /* colours */
  --colorBg: #ffffff;
  --colorSurface: #f6f8fa;
  --colorText: #1f2328;
  --colorTextMuted: #59636e;
  --colorBorder: #d1d9e0;
  --colorLink: #0969da;
  --colorStatusUp: #1a7f37;
  --colorStatusDown: #d1242f;
  --colorStatusDeploying: #9a6700;
  --colorStatusStopped: #59636e;
  --colorDanger: #d1242f;

  /* borders */
  --borderWidth: 1px;
  --borderStyle: solid;
  --borderDefault: var(--borderWidth) var(--borderStyle) var(--colorBorder);
  --borderTable: var(--borderDefault);
  --radiusSmall: 4px;
  --radiusPill: 999px;

  /* spacing */
  --spaceXs: 2px;
  --spaceS: 4px;
  --spaceM: 8px;
  --spaceL: 16px;

  /* type (system fonts only, nothing loaded from outside) */
  --fontSans: system-ui, -apple-system, "Segoe UI", sans-serif;
  --fontMono: ui-monospace, "SFMono-Regular", Consolas, monospace;
  --fontSizeBase: 13px;
  --fontSizeSmall: 12px;
  --lineHeightBase: 1.4;

  /* tables */
  --tableRowHeight: 28px;
  --tableCellPadding: var(--spaceS) var(--spaceM);

  /* misc */
  --shadowPanel: 0 1px 2px rgb(0 0 0 / 0.06);
  --transitionFast: 120ms ease-out;
  --zIndexToast: 100;
}

@media (prefers-color-scheme: dark) {
  :root {
    --colorBg: #0d1117;
    --colorSurface: #151b23;
    --colorText: #f0f6fc;
    --colorTextMuted: #9198a1;
    --colorBorder: #3d444d;
    /* ...every colour overridden here, nowhere else */
  }
}

/* app.css */
.site-table td { padding: var(--tableCellPadding); border-bottom: var(--borderTable); height: var(--tableRowHeight); }
.status-pill   { border-radius: var(--radiusPill); padding: var(--spaceXs) var(--spaceM); font-size: var(--fontSizeSmall); }
.status-up     { color: var(--colorStatusUp); }
```

**Enforced by a test (no npm/stylelint needed):** a Go test `backend/internal/web/css_test.go`
parses the CSS files and fails the build if:
- `app.css` contains a literal colour (`#…`, `rgb(`, `hsl(`, named colours) or a length
  (`px`, `rem`, `em`, `ms`, …) other than `0`;
- a `var(--x)` is used that isn't defined in `tokens.css`;
- a variable is defined but never used (warning);
- a colour variable is missing from the dark-theme override.

Limitation: CSS variables can't be used inside `@media` conditions, so breakpoints are
the one exception. They are kept in `tokens.css` as commented constants and used as
literals in `@media` lines only.

### 4.1 Site list — `GET /`

```
AutoHoster                       12 sites · 10 up · 1 down · 1 deploying    [+ Add site]
┌────────┬─────────────┬──────┬──────────────────────┬────────┬───────┬────────┬──────────────┬──────────┐
│ Name   │ Status      │ Port │ Last update          │ Commit │ CPU   │ Memory │ Net rx/tx    │ Uptime   │
├────────┼─────────────┼──────┼──────────────────────┼────────┼───────┼────────┼──────────────┼──────────┤
│ this   │ ● Up        │ 8100 │ 2 h ago              │ a1b2c3d│ 1.2 % │ 84 MiB │ 0.002/0.001  │ 2 d 4 h  │
│ that   │ ● Down      │ 8101 │ 9 d ago              │ 9f8e7d6│ —     │ —      │ —            │ —        │
│ blog   │ ◐ Deploying │ 8102 │ just now             │ 4c5d6e7│ 35 %  │ 210 MiB│ 0.010/0.000  │ —        │
└────────┴─────────────┴──────┴──────────────────────┴────────┴───────┴────────┴──────────────┴──────────┘
```

- Columns: name, status, port, last update, commit (short SHA), CPU %, memory,
  network rx/tx (Gbps), uptime. Optional columns (toggle): site type, branch,
  restart count, health-check latency, folder.
- Summary bar: total / up / down / deploying.
- Everyone, admins included, sees **only their own sites** here. Admins see other
  users' site names and ports only on that user's profile (§4.5).
- Sort by any column; filter box (by name / status).
- Clicking a row opens the detail page.
- Table body refreshes every 5 s: `hx-get="/sites/rows" hx-trigger="every 5s"`.

**Status definition**

| Status | Meaning |
|---|---|
| Up | Container/process running **and** HTTP health check on its port returns 2xx/3xx |
| Down | Not running, or health check failing |
| Deploying | A deploy job is in progress |
| Stopped | Stopped on purpose by a user |
| Unknown | Never deployed |

### 4.2 Site detail — `GET /sites/{id}`

```
← Sites                                                         this    ● Up
──────────────────────────────────────────────────────────────────────────────────────
Repository   https://github.com/user/this          Branch    main
Port         8100                                  Type      Python — Gunicorn  [View Dockerfile]
Folder       /mnt/nas/hosted/this                  Container 3f9a2c1b7e04  (site-this)
Last update  2026-12-18 14:02 UTC · a1b2c3d "Fix footer"
Uptime       2 d 4 h · restarts 0                  Health    200 OK · 12 ms
Data         /var/lib/autohoster/data/12 → /data · 240 MiB

[Check for update]   [Start]   [Stop]   [Restart]

CPU  ▁▂▂▃▂▁▁▂  1.2 %     Memory ▃▃▃▄▃▃▃▃  84 / 512 MiB     Net ▁▁▂▁▁▃▁▁  0.002 / 0.001 Gbps
                                                                       (last 1 h, SVG)
Deployments
 #  Commit   Trigger   Status   Duration  When
 42 a1b2c3d  webhook   healthy  48 s      2 h ago     [Logs] [Roll back]
 41 77e1f0a  manual    failed   12 s      1 d ago     [Logs]

Live log  (container stdout/stderr, SSE)
┌──────────────────────────────────────────────────────────────────────────────┐
│ 14:02:11 Server listening on :3000                                           │
└──────────────────────────────────────────────────────────────────────────────┘

Activity: 2026-12-18 14:01 admin pressed "Check for update" from 192.168.1.20
```

**Buttons** (all HTMX `POST`s with CSRF token; each only enqueues a job)

| Button | Endpoint | Action |
|---|---|---|
| Check for update | `POST /sites/{id}/check` | `git fetch`; if remote SHA ≠ deployed SHA → pull, rebuild, restart. Otherwise shows "Already up to date". |
| Start | `POST /sites/{id}/start` | Start the container/process |
| Stop | `POST /sites/{id}/stop` | Stop it (asks for confirmation, `hx-confirm`) |
| Restart | `POST /sites/{id}/restart` | Restart without rebuilding |
| Rebuild *(sites without repo, instead of Check for update)* | `POST /sites/{id}/rebuild` | Build from the current folder contents, then restart |

For sites without a repository, the Repository line reads
"none — files managed manually, no auto-update".

Environment variables are shown by **name only**; values are never sent to the browser
after being saved (edit = overwrite).

### 4.2.1 Files panel (sites without a repository only)

Sites without a repo get a **Files** panel on their detail page: upload a folder or
files straight from the browser, and see a table of everything in the site's folder with
a delete button per row. Files are **never opened, previewed, downloaded or edited**,
only listed by name.

```
Files                                       [ Upload folder ]  [ Upload files ]
  Mode: (•) Merge — add / overwrite   ( ) Replace all — folder will match the upload
  [x] Put folder contents in site root (strip "mysite/")   [ ] Rebuild after upload
┌───────────────────────────────────┬──────────────────────┬──────────┐
│ Name                              │ Last uploaded        │          │
├───────────────────────────────────┼──────────────────────┼──────────┤
│ css/                              │ 2026-12-19 10:12 UTC │ [Delete] │
│     style.css                     │ 2026-12-19 10:12 UTC │ [Delete] │
│ img/                              │ 2026-12-18 17:40 UTC │ [Delete] │
│     logo.png                      │ 2026-12-18 17:40 UTC │ [Delete] │
│ Dockerfile                        │ 2026-12-19 10:12 UTC │ [Delete] │
│ index.html                        │ 2026-12-19 10:12 UTC │ [Delete] │
└───────────────────────────────────┴──────────────────────┴──────────┘
⚠ Files changed since last build (10:05 UTC) — [ Rebuild ]
```

**Table ("file map")**
- Plain HTML table: folders first, then files, alphabetical. Contents are indented under
  their folder, and the full relative path is shown in a `title` tooltip.
- Columns: **Name**, **Last uploaded** (the file's modification time, set when it was
  uploaded; for folders, the newest file inside), **Delete**.
- Read with `Lstat` only, so file contents are never read. Symlinks are shown as
  `name → (link)` and never followed.
- AutoHoster's own temp files (`.autohoster-*`) are hidden.
- Paginated past 1 000 rows.

**Uploading**
- **Upload folder** uses `<input type="file" webkitdirectory multiple>`, which all
  current browsers support. **Upload files** uses `<input type="file" multiple>`.
  Relative paths come from each file's `webkitRelativePath`.
- Upload progress is shown with HTMX's `htmx:xhr:progress` event.
- **Merge** (default): new files are added, files with the same path are overwritten,
  nothing else is touched.
- **Replace all** (asks for confirmation): the upload goes into a staging folder
  `.autohoster-staging-<id>` first. Only when the whole upload has succeeded is it
  swapped in place of the old contents. A failed or cancelled upload never leaves the
  site half-replaced.
- Uploading does **not** rebuild automatically unless "Rebuild after upload" is ticked.
  The panel shows a "Files changed since last build" warning with a Rebuild button.

**Deleting**
- Each row has **[Delete]** (`hx-post`, `hx-confirm`; HTMX removes the row on success).
- Deleting a folder deletes everything inside it. The confirmation says how much:
  "Delete folder css/ and its 12 files?"
- The site's root folder itself can't be deleted here (use Delete site).

**Endpoints** (all require login + CSRF, and refuse sites that have a repo)

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/sites/{id}/files` | File table (HTMX partial) |
| `POST` | `/sites/{id}/files` | Upload (multipart, streamed) |
| `POST` | `/sites/{id}/files/delete` | Delete a file or folder (path in form body) |

Security rules for uploads and deletes are in §9.9.

### 4.3 Host a new site — `GET /sites/new`

```
Host a new site
─────────────────────────────────────────────────────────────────────────────────────
Repository URL    [ https://github.com/user/this     ]  ✔ reachable · default branch main
                    (leave empty = no repo, files placed manually, no auto-update)
Project name   *  [ This                             ]  ✔ available
Folder name    *  [ this                             ]  ✔ /mnt/nas/hosted/this is free
Port              [                                  ]  ✔ empty → next free port 8103
Site type      *  [ Python — Gunicorn (Flask, Django)        ▾ ]
                  ┌ Static site (HTML / CSS / JS)
                  │ Python — Gunicorn (Flask, Django)
                  │ Python — Uvicorn (FastAPI)
                  │ Node.js
                  │ PHP
                  │ Custom Dockerfile
                  └ Docker Compose
  ── Python — Gunicorn settings ──────────────────────────────
  Python version  [ 3.13 ▾ ]     Requirements file [ requirements.txt ]
  WSGI app        [ app:app        ]  ✔        Workers [ 2 ]

▸ Advanced  (branch, container port, health-check path, data mount path (/data), env vars,
             deploy key for private repos, auto-deploy on/off)

                                                            [ Check ]
```

**Fields and checks**

| Field | Required | Checks before proceeding |
|---|---|---|
| Repository URL | **Optional** | Empty → site without repo (see below). Filled in → `https://`, `ssh://` or `git@host:path` form only; ≤ 512 chars; **reachable**: `git ls-remote --symref -- <url> HEAD` succeeds within 15 s (also detects the default branch). For private repos, generate a deploy key under Advanced first and add its public key to the repo. |
| Project name | Yes | 1–64 chars (letters, digits, space, `-`, `_`); unique (case-insensitive) |
| Folder name | Yes (pre-filled from project name as a slug, editable) | Matches `^[a-z0-9][a-z0-9-]{0,62}$`; unique in DB; NAS mounted (marker file present). **With repo:** `SITES_ROOT/<folder>` must not exist yet, or be empty. **Without repo:** the folder may already exist with your files; if it doesn't exist, an empty one is created |
| Port | **Optional** | Empty → the lowest free port in the range is used (shown as a preview). Filled in → number, **inside the configured range**, not deny-listed, not used by another site, and not in use by any program on the machine (`net.Listen` test) |
| Site type | Yes (dropdown) | Must be one of the types in §6.1. Choosing a type loads its settings below the dropdown (HTMX `hx-get="/sites/new/type-fields?type=…"`, `hx-trigger="change"`), pre-filled with defaults; each setting is validated as listed in §6.1 |

**Flow**
1. **Live checks:** each field is checked as you type/leave it (HTMX
   `hx-post="/sites/new/check/<field>"`, `hx-trigger="change, keyup changed delay:500ms"`),
   with a ✔ or an error message next to it. These are rate-limited.
2. **Check:** submits the whole form. The server runs **all** checks again (browser-side
   results are never trusted). If anything fails, the form comes back with errors and
   nothing is created.
3. **Confirm:** if everything passes, a summary shows the final values, including the
   port that will be used → **[ Host site ]** / **[ Back ]**.
4. **Create:** in one transaction the server checks once more (names, folder, port,
   using the port lock from §4.4), inserts the site and enqueues the first `deploy` job.
   If the port was taken in the meantime: "Port 8103 was just taken, choose another or
   leave it empty".
5. The executor creates the folder (if needed), clones the repo (if one was given),
   builds and starts the site. You're redirected to the site's detail page with the live
   clone/build log.

**Sites without a repository**
- Leaving the Repository URL empty creates a site that runs from whatever files are in
  its folder on the NAS: **uploaded through the Files panel** (§4.2.1) or copied there
  directly.
- **No auto-update:** no webhook, no poller, `auto_deploy` is forced off, and the
  **Check for update** button is replaced by **Rebuild** (build again from the current
  folder contents, then restart).
- If the folder is empty, the site stays `Unknown` and the detail page says:
  "No files yet. Upload your site below (or copy it into /mnt/nas/hosted/<folder>),
  then press Rebuild."
- "Last update" shows the time of the last build; the Commit column shows `local`.
- A repository can be added later in **Edit site**. Because the folder's files will be
  replaced by the repo's contents, this needs an explicit confirmation.

Notes
- The **Port** field is the host port your reverse proxy forwards the domain to. The
  port the app listens on *inside* its container comes from the site type (e.g. 8000 for
  Gunicorn, 3000 for Node.js) and can be overridden under Advanced.
- Branch defaults to the repo's default branch.
- The site type can be changed later in **Edit site**; that triggers a rebuild.
- The folder name can't be changed after creation (no moving folders on the NAS in
  Phase 1). Port can be changed later in **Edit site**, with the same checks, followed
  by a restart.
- Every create/edit is written to the audit log.

### 4.3.1 Other pages
- **Edit site:** same form and checks as above (folder name read-only).
- **Settings** *(admins only)*: port range (start / end), shows how many ports are used / free.
- **Accounts** *(admins only)*: invite links, account list, user profiles (§4.5).
- **Register** (via invite link only): §4.5.
- **Login** (password + TOTP), **My account** for everyone (change password, reset own
  2FA, active sessions, "log out everywhere").
- **Audit log:** filterable. Users see only their own logins and actions on their own
  sites. Admins additionally see account-level events (§4.5).
- The top bar shows **Accounts** and **Settings** only to admins.

### 4.4 Port range & automatic assignment

The admin enters a port range in the Settings page (e.g. `8100`–`8199`). It is stored
in MySQL (`settings` table) and every site gets one port from that range.

**Assignment rules**
1. On site creation, if the Port field is empty, the server picks the **lowest free
   port** in the range. If a port was entered, it must pass the checks in §4.3.
2. "Free" means: not in `sites.host_port` **and** not in a small deny-list
   (AutoHoster's own dashboard/webhook ports, MySQL `3306`, SSH `22`, `80/443`).
3. Done inside one transaction so two sites created at the same time can never get the
   same port:
   ```sql
   START TRANSACTION;
   SELECT port_range_start, port_range_end FROM settings WHERE id = 1 FOR UPDATE;  -- serialises assignment
   SELECT host_port FROM sites WHERE host_port BETWEEN ? AND ? ORDER BY host_port;
   -- Go: walk the range, take the first port not in the result or deny-list
   INSERT INTO sites (..., host_port) VALUES (..., ?);
   COMMIT;
   ```
   `sites.host_port` is also `UNIQUE` as a final guard.
4. If the range is full, site creation fails with "No free ports in range 8100–8199".
5. Before starting a site, the executor checks the port is not taken by some other
   program on the host (`net.Listen` test). If it is, the deploy fails with a clear
   error and the site is marked `down`; the admin can reassign it.
6. When a site is deleted its port becomes free again.

**Changing the range**
- Validation: `1024 ≤ start ≤ end ≤ 65535`, and the range must not include deny-listed ports.
- Shrinking the range is refused while sites use ports outside the new range; the UI lists
  those sites and offers **"Reassign to new range"**, which gives each a new port and
  queues a restart (container port mapping changes).
- Every change is written to the audit log.

### 4.5 Accounts, roles & site ownership

AutoHoster has **multiple accounts**. Every site belongs to exactly one account.

**Roles**

| Role | Can do |
|---|---|
| `user` | Create, manage and delete **only their own** sites, up to their **site limit**. Never sees, lists or affects anyone else's sites, files, logs, metrics or activity. |
| `admin` | Manage their **own** sites like any user, plus: the **Accounts** page (create **invite links**, set each user's site limit, block new sites, reset, disable, delete), **usage and Start / Stop / Restart** of other users' sites on their profile, the **Archived sites** area, the **Settings** page (port range) and the account-level audit log. |

**Admins don't see other users' sites in their site list.** The Sites page shows only
the admin's own sites, exactly like for a user. The only place an admin sees another
user's sites is that user's **profile** (below). There the admin sees, per site:
**name, port, status, usage** (CPU, memory, network in Gbps, persistent data size,
uptime, restart count) and can press **Start / Stop / Restart**, so they can spot a
site that's causing problems and see whether a restart fixes it.

Admins can **never** see a user's **files** (site folder or persistent data), logs,
env vars, deploy keys, site settings, repo or deployments, and can't edit, rebuild,
deploy or delete a user's site.

**The admin role can only be set manually in MySQL.** There is no page, form, API
endpoint or CLI flag that grants or removes it:
```sql
-- run by a MySQL administrator, not by AutoHoster
UPDATE autohoster.users SET role = 'admin' WHERE username = 'alice';
```
- Enforced in MySQL itself, not only in the code: AutoHoster's runtime MySQL account has
  **no `INSERT` or `UPDATE` privilege on the `role` column** (column-level grants, §7).
  Even a bug or SQL injection in AutoHoster can't make anyone admin.
- The role is read from the database on **every request**, never cached in the session,
  so a change made in MySQL takes effect immediately.
- **First admin (bootstrap):** on the server run `autohoster invite create`, which prints
  one invite link. Register with it, then promote that account with the SQL above. The
  CLI can only make invite links, never admins.

#### Invite links & sign-up — `GET /register?invite=<token>`

Registration is **invite-only**. Without a valid invite link, `/register` only says
"AutoHoster is invite-only. Ask an admin for an invite link."

1. An admin clicks **New invite link** on the Accounts page, optionally adds a label
   (e.g. "for Sam") and gets a link like `https://<dashboard>/register?invite=…`. It is
   shown **once**; the admin passes it on to the person directly.
2. The person opens the link and registers **themselves**: username and password.
3. **Set up 2FA (mandatory).** The account becomes `active` only after a correct TOTP
   code. The invite is used up at that moment. Unfinished sign-ups are deleted after
   1 hour and the invite can be used again until it expires.
4. The new account starts with a **site limit of 0**: the user can log in, but
   **Host a new site** is disabled with the note *"Your site limit is 0. An admin has to
   raise it before you can host sites."*
5. An admin raises the limit to a chosen number on the user's profile. From then on the
   user can host up to that many sites.

```
Create your AutoHoster account          (invite: "for Sam", valid until 2026-12-26)
  Username   [ sam            ]  ✔ available
  Password   [ ••••••••••••   ]  ✔ 14 characters
  Repeat     [ ••••••••••••   ]
                                   [ Continue ]
→ Set up two-factor authentication (scan QR code, enter the 6-digit code) → done
```

**Invite rules**
- Each invite works for **one** account, expires after 7 days (configurable when
  creating it) and can be **revoked** before it's used.
- The token is 256 bits of randomness; only its SHA-256 is stored, so a database leak
  doesn't reveal usable invite links.
- Invalid, used, expired and revoked invites all show the same "invite not valid"
  message. Attempts are rate-limited per IP.
- No e-mail address is asked for or stored (privacy). Forgotten password or lost 2FA
  device → an admin issues a **one-time reset link** (valid 24 h, shown once, only its
  SHA-256 stored), passed on the same way.
- Username and password rules: §9.2.

#### Accounts page — `GET /admin/accounts` (admins only)

```
Invite links                                                        [ + New invite link ]
┌─────────────┬────────────┬────────────┬─────────────────────┬──────────┐
│ Label       │ Created    │ Expires    │ Status              │          │
├─────────────┼────────────┼────────────┼─────────────────────┼──────────┤
│ for Sam     │ 2026-12-10 │ —          │ Used by sam         │          │
│ for Jo      │ 2026-12-19 │ 2026-12-26 │ Open                │ [Revoke] │
└─────────────┴────────────┴────────────┴─────────────────────┴──────────┘

Accounts                         Filter: (•) All  ( ) Limit 0 — waiting  ( ) Disabled
┌──────────┬───────┬──────────┬──────────────┬───────────┬────────────┐
│ Username │ Role  │ Status   │ Sites / limit│ Last login│ Registered │
├──────────┼───────┼──────────┼──────────────┼───────────┼────────────┤
│ admin    │ admin │ Active   │ 3 / —        │ just now  │ 2026-12-01 │
│ sam      │ user  │ Active   │ 2 / 5        │ 2 h ago   │ 2026-12-10 │
│ jo       │ user  │ Active   │ 0 / 0  ⚑     │ 1 h ago   │ 2026-12-19 │
└──────────┴───────┴──────────┴──────────────┴───────────┴────────────┘
⚑ = registered, waiting for a site limit          click a username to open the profile
```

#### User profile — `GET /admin/accounts/{id}` (admins only)

```
← Accounts                                                     sam · user · Active
Registered 2026-12-10 · last login 2 h ago · 2FA on

Site limit [ 5 ] [ Save ]   [x] Block new sites      [ Reset password / 2FA ] [ Disable ] [ Delete ]

Sites (2 of 5)                                                     refreshes every 5 s
┌───────────┬──────┬───────────┬────────┬─────────┬──────────────┬──────────┬─────────┬──────────┬───────────────────────────┐
│ Name      │ Port │ Status    │ CPU    │ Memory  │ Net rx / tx  │ Data     │ Uptime  │ Restarts │                           │
│           │      │           │        │         │ (Gbps)       │          │         │          │                           │
├───────────┼──────┼───────────┼────────┼─────────┼──────────────┼──────────┼─────────┼──────────┼───────────────────────────┤
│ portfolio │ 8107 │ ● Up      │ 0.3 %  │ 40 MiB  │ 0.001/0.000  │ 0 B      │ 4 d 2 h │ 0        │ [Start] [Stop] [Restart]  │
│ recipes   │ 8106 │ ● Up      │ 97 %   │ 498 MiB │ 0.210/0.190  │ 1.2 GiB  │ 0 d 1 h │ 14 ⚠     │ [Start] [Stop] [Restart]  │
└───────────┴──────┴───────────┴────────┴─────────┴──────────────┴──────────┴─────────┴──────────┴───────────────────────────┘
Files, logs and settings of a user's sites are private and never shown here.
```

- **Usage** comes from the same metrics sampler as the owner's view (§2), but only these
  numbers are passed to the page. Rows that look like trouble (CPU or memory near the
  limit, many restarts, down) are marked ⚠.
- **Start / Stop / Restart** queue the same jobs the owner's buttons do. Stop asks for
  confirmation. The owner sees it in their activity feed, e.g. "Admin stopped this site
  (2026-12-19 14:02 UTC)". A site stopped by an admin stays stopped until the owner or
  an admin starts it.
- **Site limit:** any number ≥ 0. Lowering it below the user's current number of sites
  doesn't remove sites; the user just can't create more until they are under the limit.
- **Block new sites:** the user keeps full control of their **existing** sites
  (modify, update, start/stop, delete) but can't create new ones, whatever their limit.
  **Host a new site** shows "Creating new sites is blocked for your account."
- **Reset password / 2FA:** clears it, logs the user out everywhere and shows a one-time
  reset link.
- **Disable:** the user can't log in and all their sessions end at once. Their sites keep
  running. **Enable** reverses it.
- **Delete:** the account is removed and **all its sites are stopped and archived**
  (see below). **No files are deleted**: site folders on the NAS and persistent data on
  the server stay where they are. Requires a typed confirmation of the username.
- **Admin profiles have no action buttons:** admin accounts can't be disabled, deleted
  or reset from the site (that also happens in MySQL), so one compromised admin login
  can't lock out the others.
- Sensitive account actions require re-entering the admin's password or TOTP (§9.2).
- Every account action and every admin start/stop/restart goes to the audit log.

#### Archived sites — `GET /admin/archived` (admins only, hidden from everyone else)

When an account is deleted, its sites move here: containers stopped and removed, images
kept for a while, **site folder and persistent data kept untouched**.

```
Archived sites
┌───────────┬───────────────┬──────────────┬────────────┬─────────────────────────┐
│ Name      │ Former owner  │ Type         │ Archived   │                         │
├───────────┼───────────────┼──────────────┼────────────┼─────────────────────────┤
│ old-blog  │ alex          │ Static site  │ 2026-12-15 │ [Transfer to account…]  │
└───────────┴───────────────┴──────────────┴────────────┴─────────────────────────┘
```

- Shows only name, former owner's username, site type and archive date. No files, no
  logs, no settings.
- The archived site's **port is released** back to the range; its **folder name stays
  reserved** (its files still exist on the NAS).
- **Transfer to account…** gives the site to an existing account (it counts against
  that account's site limit, gets a free port and starts **stopped**). The new owner
  then has normal access to it.
- There is no "delete files" button: removing an archived site's files is done by hand
  on the NAS / server.

#### How site privacy is enforced

- `sites.owner_id` links each site to its owner.
- Every site route loads the site through one helper, `loadOwnSite(ctx, siteId)`, which
  runs `WHERE id = ? AND owner_id = ?` with the **logged-in account's id, for admins
  too**. There is no "admin can load any site" path.
- Someone else's site answers **404 Not Found**, not 403, so nobody can tell it exists.
- This covers every route: site pages, all buttons, files (list/upload/delete), log
  streams (SSE), metrics, deployments, rollbacks and the "Check" endpoints of the form.
- Admin access to other users' sites goes **only** through separate admin routes:
  - `GET /admin/accounts/{uid}` uses `ListSiteUsageForOwner`, whose result type has only
    name, port, status and usage numbers, so a template can't accidentally show more;
  - `POST /admin/accounts/{uid}/sites/{sid}/start|stop|restart` uses
    `loadSiteForAdminControl`, which can only queue those three job types.
  No admin route reads site folders, data, logs, env vars or settings.
- Name checks don't leak other users' sites: project names are unique **per user**.
  Folder names must be unique on the NAS, but a taken folder name only says
  "Folder name not available", without saying whose it is.
- Jobs are created only after `loadOwnSite`, so nobody can queue a job for a site that
  isn't theirs.
- The **site limit** and **Block new sites** are checked inside the create transaction
  (`SELECT max_sites, site_creation_blocked FROM users WHERE id = ? FOR UPDATE` + count
  of own sites), so parallel requests can't get around them.
- Audit log: users see their own entries, including admin actions on their sites.
  Admins see account-level events (invites, sign-ups, logins, limit changes, blocks,
  disables, deletes, archive/transfer), site create/delete events and admin
  start/stop/restart, with site name and port only. Never file paths or other details
  of other users' sites.
- Automated tests: for every site route, account B (user **or admin**) requesting
  account A's site gets 404 and changes nothing.

---

## 5. Deploy Pipeline

1. **Trigger** — one of:
   - Webhook `POST /hooks/{siteId}` (verify HMAC `X-Hub-Signature-256`, constant-time compare)
   - Poller: `git ls-remote origin refs/heads/<branch>` every N seconds, compare to last deployed SHA
   - "Check for update" button / API call
2. **Enqueue** — insert a `deployments` row (`queued`) and a `jobs` row.
3. **Fetch** — executor claims the job, then in `SITES_ROOT/<folder_name>`:
   `git fetch origin && git reset --hard origin/<branch>`.
   Skipped for sites without a repository (they are built from the folder as it is,
   and only via the Rebuild button).
4. **Build** — generate the Dockerfile for the site type (§6.1) and build it
   (`site-{id}:{sha}`; for sites without repo `site-{id}:local-<timestamp>`).
5. **Start** — Phase 1: stop old container, start new one publishing the site's port
   (short downtime). Phase 3: blue-green — AutoHoster's built-in port proxy owns the
   site's port and forwards to the current container, which runs on an internal port
   bound to `127.0.0.1`. The new container is started next to the old one, then the proxy
   switches over. The owner's reverse proxy keeps pointing at the same port and never
   needs changing.
6. **Health check** — HTTP GET on the configured path until healthy or timeout.
7. **Switch** (Phase 3) — atomically point the port proxy at the new container;
   in-flight requests to the old one finish first.
8. **Cleanup** — stop the old container; keep the last N images for rollback.
9. **Record** — mark deployment `healthy` or `failed`; update `deployed_sha` and
   `last_deployed_at`.

Live build/run logs are streamed to the browser with **Server-Sent Events** using the
HTMX SSE extension.

---

## 6. Site Types & Runtime Adapters

### 6.1 Site types (the "Site type" dropdown)

Every site type runs in its **own Docker container**. For every type except Custom
Dockerfile and Docker Compose, AutoHoster **generates the Dockerfile itself** from a
built-in template, so the repo or uploaded folder doesn't need one.

| Site type | For | Settings (defaults) | Generated image / start command | Container port | Phase |
|---|---|---|---|---|---|
| **Static site** | HTML / CSS / JS, built SPAs | Web root (`.`); optional build command + output folder (e.g. `npm run build` → `dist`) | `nginxinc/nginx-unprivileged` serving the web root; optional Node build stage first | 8080 | 1 |
| **Python — Gunicorn** | Flask, Django (WSGI) | Python version (dropdown); requirements file (`requirements.txt`); WSGI app (`app:app`, e.g. `mysite.wsgi:application`); workers (`2`) | `python:<ver>-slim`, `pip install -r <file>`, `gunicorn --bind 0.0.0.0:8000 --workers <n> <app>` | 8000 | 1 |
| **Python — Uvicorn** | FastAPI, Starlette (ASGI) | Python version; requirements file; ASGI app (`main:app`); workers (`1`) | `python:<ver>-slim`, `uvicorn <app> --host 0.0.0.0 --port 8000 --workers <n>` | 8000 | 1 |
| **Node.js** | Express, Next.js, Nuxt, … | Node version (LTS dropdown); install command (`npm ci`); optional build command (`npm run build`); start command (`npm start`) | `node:<ver>-slim`, `NODE_ENV=production`, `PORT=3000` set for the app | 3000 | 1 |
| **PHP** | Plain PHP, Laravel | PHP version; web root (`public`); run `composer install` (on/off) | `php:<ver>-apache` with DocumentRoot = web root, Apache on 8080 | 8080 | 2 |
| **Custom Dockerfile** | Anything else | Dockerfile path (`Dockerfile`); container port (from `EXPOSE`, or entered) | The repo's/folder's own Dockerfile | from `EXPOSE` | 1 |
| **Docker Compose** | Multi-container apps (**admins only**, §9.10) | Compose file (`compose.yaml`); which service + port is the site | `docker compose` | entered | 4 |

More types can be added later as templates (Go binary, Ruby/Puma, Java, .NET).

**How the generated Dockerfile is used**
- Templates are Go `text/template` files embedded in the binary.
- The generated Dockerfile is **added to the build context stream** as
  `.autohoster.Dockerfile` when calling the Docker SDK's `ImageBuild`. It is **never
  written into the site's folder** on the NAS.
- If the repo/folder has its own Dockerfile but a different type is selected, it is
  ignored. The form shows a hint: "This repo has a Dockerfile, choose Custom Dockerfile
  to use it".
- The detail page has **View Dockerfile** (read-only) to see exactly what is built.
- Generated images: base images pinned by digest (updated on purpose, not silently),
  app runs as a non-root user (`USER 10001`), no build tools left in the final image
  (multi-stage where useful).
- **Language versions** are dropdowns with a fixed list maintained in AutoHoster
  (e.g. the currently supported Python and Node.js LTS releases), never free text.

**Validation of type settings** (these values end up inside a Dockerfile, so they are
strict)
- App entries (`app:app`): `^[A-Za-z_][A-Za-z0-9_.]*:[A-Za-z_][A-Za-z0-9_]*$`.
- File/folder settings (requirements file, web root, Dockerfile path, compose file):
  same path rules as uploads (§9.9), relative, inside the site folder.
- Commands (install/build/start): only `A–Z a–z 0–9 space _ . / : = @ + -`, no quotes,
  no `;`, `&`, `|`, `$`, backticks or newlines; ≤ 256 chars. They are split on spaces
  and written in Dockerfile **exec form** (`RUN ["npm","run","build"]`) via JSON
  encoding, so they can never inject extra Dockerfile instructions or shell syntax.
  Anything more complex → use Custom Dockerfile.
- Workers: integer 1–32.

**Later (Phase 2):** suggest a type automatically by looking at the repo
(`package.json` → Node.js, `requirements.txt` + `wsgi.py` → Gunicorn, only
`index.html` → Static, `Dockerfile` → Custom).

### 6.2 Runtime adapters

Every way of running a site implements one Go interface:

```go
type RuntimeAdapter interface {
	Build(ctx context.Context, site Site, commitSha string, logs io.Writer) (artifactRef string, err error)
	Start(ctx context.Context, site Site, artifactRef string) (endpoint string, err error)
	Stop(ctx context.Context, site Site) error
	Restart(ctx context.Context, site Site) error
	HealthCheck(ctx context.Context, site Site, endpoint string) (bool, error)
	Stats(ctx context.Context, site Site) (SiteStats, error)
	StreamLogs(ctx context.Context, site Site, out io.Writer) error
}
```

| Adapter | Build | Restart | Phase |
|---|---|---|---|
| `docker` | Docker SDK `ImageBuild` (generated or custom Dockerfile) | Container restart / swap | 1 |
| `compose` | `docker compose build` | `docker compose up -d` | 4 |
| `systemd` | Type's install/build commands on the host | `systemctl restart site-{id}` | 4 |
| `pm2` | Type's install/build commands on the host | `pm2 reload site-{id}` | 4 |

All site types use the `docker` adapter by default (best isolation). `systemd` / `pm2`
are an optional "run on host instead of Docker" choice for Python and Node.js sites in
Phase 4, with weaker isolation.

> Note: Go requires exported names to be PascalCase (`Build`, `RuntimeAdapter`);
> unexported functions and variables use camelCase (`claimNextJob`, `siteId`).

---

## 7. Data Model (MySQL)

```sql
CREATE TABLE users (
    id                  BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    username            VARCHAR(64)    NOT NULL UNIQUE,
    role                ENUM('user','admin') NOT NULL DEFAULT 'user', -- changed ONLY manually in MySQL
    status              ENUM('setup','active','disabled') NOT NULL DEFAULT 'setup', -- 'setup' until 2FA is confirmed
    password_hash       VARCHAR(255)   NULL,          -- argon2id; NULL only while a reset is pending
    totp_secret         VARBINARY(255) NULL,          -- encrypted; NULL until 2FA is set up
    reset_token_hash    BINARY(32)     NULL,          -- SHA-256 of one-time reset link token
    reset_token_expires DATETIME(6)    NULL,
    invite_id           BIGINT UNSIGNED NULL,         -- invite used to register
    max_sites           INT UNSIGNED   NOT NULL DEFAULT 0, -- 0 until an admin raises it
    site_creation_blocked BOOLEAN      NOT NULL DEFAULT FALSE, -- admin: may only manage existing sites
    failed_logins       INT UNSIGNED   NOT NULL DEFAULT 0,
    locked_until        DATETIME(6)    NULL,
    last_login_at       DATETIME(6)    NULL,
    created_at          DATETIME(6)    NOT NULL
);

CREATE TABLE invites (
    id                BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    token_hash        BINARY(32)     NOT NULL UNIQUE, -- SHA-256; the raw token is only in the link
    label             VARCHAR(64)    NULL,            -- e.g. "for Sam"
    created_by        BIGINT UNSIGNED NOT NULL,       -- admin
    created_at        DATETIME(6)    NOT NULL,
    expires_at        DATETIME(6)    NOT NULL,
    used_by           BIGINT UNSIGNED NULL,           -- account that registered with it
    used_at           DATETIME(6)    NULL,
    revoked_at        DATETIME(6)    NULL,
    FOREIGN KEY (created_by) REFERENCES users(id)
);

-- Admin accounts can't be deleted by AutoHoster (only by a MySQL administrator,
-- who first sets role back to 'user').
CREATE TRIGGER users_protect_admin_delete BEFORE DELETE ON users FOR EACH ROW
    IF OLD.role = 'admin' THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'admin accounts are managed in MySQL';
    END IF;

CREATE TABLE settings (                             -- single row, id = 1
    id                TINYINT UNSIGNED PRIMARY KEY,
    port_range_start  SMALLINT UNSIGNED NOT NULL,
    port_range_end    SMALLINT UNSIGNED NOT NULL,
    updated_at        DATETIME(6)    NOT NULL,
    updated_by        BIGINT UNSIGNED NULL,
    CHECK (id = 1),
    CHECK (port_range_start >= 1024 AND port_range_start <= port_range_end)
);

CREATE TABLE sessions (
    id_hash           BINARY(32)     PRIMARY KEY,     -- SHA-256 of session token; raw token only in cookie
    user_id           BIGINT UNSIGNED NOT NULL,
    csrf_token        BINARY(32)     NOT NULL,
    ip                VARCHAR(45)    NOT NULL,
    user_agent        VARCHAR(255)   NOT NULL,
    created_at        DATETIME(6)    NOT NULL,
    last_seen_at      DATETIME(6)    NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE sites (
    id                BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    owner_id          BIGINT UNSIGNED NULL,           -- the account that owns this site (§4.5); NULL only when archived
    archived_at       DATETIME(6)    NULL,            -- set when the owner account was deleted
    archived_owner    VARCHAR(64)    NULL,            -- former owner's username, for the Archived sites page
    name              VARCHAR(128)   NOT NULL,        -- unique per owner (see UNIQUE below)
    folder_name       VARCHAR(63)    NOT NULL UNIQUE, -- SITES_ROOT/<folder_name>, unique on the NAS
    repo_url          VARCHAR(512)   NULL,            -- NULL = no repo, manual files, never auto-updates
    branch            VARCHAR(255)   NULL,            -- NULL when no repo
    site_type         ENUM('static','python_gunicorn','python_uvicorn','nodejs',
                           'php','custom_dockerfile','compose') NOT NULL,
    type_config       JSON           NOT NULL,        -- per-type settings (§6.1): versions, app entry, commands, web root...
    run_on            ENUM('docker','systemd','pm2') NOT NULL DEFAULT 'docker',
    host_port         SMALLINT UNSIGNED NULL UNIQUE,  -- auto-assigned from settings port range; NULL when archived
    data_mount_path   VARCHAR(255)   NOT NULL DEFAULT '/data', -- where /var/lib/autohoster/data/<id> is mounted
    data_size_bytes   BIGINT UNSIGNED NULL,           -- measured by the monitor
    stopped_by_admin  BOOLEAN        NOT NULL DEFAULT FALSE,
    container_port    SMALLINT UNSIGNED NULL,         -- port the app listens on inside container
    health_check_path VARCHAR(255)   NOT NULL DEFAULT '/',
    deploy_key        VARBINARY(4096) NULL,           -- encrypted SSH private key
    webhook_secret    VARBINARY(255) NULL,            -- encrypted
    env_vars          BLOB           NULL,            -- encrypted JSON
    auto_deploy       BOOLEAN        NOT NULL DEFAULT TRUE, -- forced FALSE when repo_url IS NULL
    poll_interval_sec INT UNSIGNED   NULL,            -- NULL = webhook only
    status            ENUM('unknown','up','down','deploying','stopped','archived') NOT NULL DEFAULT 'unknown',
    status_checked_at DATETIME(6)    NULL,
    container_id      VARCHAR(64)    NULL,
    started_at        DATETIME(6)    NULL,            -- for uptime
    restart_count     INT UNSIGNED   NOT NULL DEFAULT 0,
    deployed_sha      CHAR(40)       NULL,
    last_deployed_at  DATETIME(6)    NULL,
    created_at        DATETIME(6)    NOT NULL,
    updated_at        DATETIME(6)    NOT NULL,
    FOREIGN KEY (owner_id) REFERENCES users(id),     -- no cascade: sites are archived (owner_id = NULL) before the user row is deleted
    CHECK (owner_id IS NOT NULL OR archived_at IS NOT NULL),
    UNIQUE KEY uq_sites_owner_name (owner_id, name),
    INDEX idx_sites_owner (owner_id)
);

CREATE TABLE deployments (
    id           BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    site_id      BIGINT UNSIGNED NOT NULL,
    commit_sha   CHAR(40)     NULL,                  -- NULL for sites without repo
    commit_msg   VARCHAR(255) NULL,
    trigger_type ENUM('webhook','poll','manual','rebuild','rollback') NOT NULL,
    triggered_by BIGINT UNSIGNED NULL,               -- user id for manual
    status       ENUM('queued','building','starting','healthy','failed','rolled_back') NOT NULL,
    artifact_ref VARCHAR(255) NULL,                  -- e.g. image tag site-12:abc123
    error        TEXT         NULL,
    started_at   DATETIME(6)  NULL,
    finished_at  DATETIME(6)  NULL,
    created_at   DATETIME(6)  NOT NULL,
    FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE,
    INDEX idx_deployments_site (site_id, created_at)
);

CREATE TABLE jobs (
    id            BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    site_id       BIGINT UNSIGNED NOT NULL,
    action        ENUM('check','deploy','rebuild','start','stop','restart','rollback') NOT NULL,
    deployment_id BIGINT UNSIGNED NULL,
    status        ENUM('pending','running','done','failed') NOT NULL DEFAULT 'pending',
    locked_by     VARCHAR(128) NULL,                 -- executor id
    locked_at     DATETIME(6)  NULL,
    attempts      INT UNSIGNED NOT NULL DEFAULT 0,
    created_at    DATETIME(6)  NOT NULL,
    FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE,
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

CREATE TABLE site_metrics (                         -- sampled every 15 s, kept 7 days
    site_id       BIGINT UNSIGNED NOT NULL,
    sampled_at    DATETIME(6)  NOT NULL,
    cpu_percent   FLOAT        NOT NULL,
    mem_bytes     BIGINT UNSIGNED NOT NULL,
    mem_limit     BIGINT UNSIGNED NULL,
    net_rx_gbps   DOUBLE       NOT NULL,
    net_tx_gbps   DOUBLE       NOT NULL,
    health_ms     INT UNSIGNED NULL,
    PRIMARY KEY (site_id, sampled_at),
    FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE
);

CREATE TABLE audit_log (                            -- append-only
    id            BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
    user_id       BIGINT UNSIGNED NULL,
    action        VARCHAR(64)  NOT NULL,             -- login_ok, login_fail, site_stop, ...
    site_id       BIGINT UNSIGNED NULL,
    ip            VARCHAR(45)  NOT NULL,
    detail        JSON         NULL,                 -- never contains secrets
    created_at    DATETIME(6)  NOT NULL,
    INDEX idx_audit_time (created_at)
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

All timestamps are stored in UTC. Only one job per site runs at a time.

**MySQL accounts and privileges**

| MySQL account | Used by | Privileges |
|---|---|---|
| `autohoster_migrate` | `autohoster migrate` only | DDL (`CREATE`, `ALTER`, `INDEX`, `TRIGGER`, …) on the `autohoster` schema |
| `autohoster` | `serve` and `executor` at runtime | DML only, and **no write access to `users.role`** |
| a MySQL administrator (you) | Manual admin promotion | Full; the only one that may change `role` |

```sql
-- runtime account: every table except users gets normal DML
GRANT SELECT, INSERT, UPDATE, DELETE ON autohoster.sites        TO 'autohoster'@'localhost';
-- (same for settings, sessions, deployments, jobs, deploy_logs, site_metrics)
GRANT SELECT, INSERT ON autohoster.audit_log TO 'autohoster'@'localhost';   -- append-only

-- users table: column-level grants that leave out `role`
GRANT SELECT, DELETE ON autohoster.users TO 'autohoster'@'localhost';
GRANT INSERT (username, status, password_hash, totp_secret, invite_id, created_at)
      ON autohoster.users TO 'autohoster'@'localhost';           -- no role, no max_sites: defaults apply
GRANT UPDATE (status, password_hash, totp_secret, reset_token_hash, reset_token_expires,
              max_sites, site_creation_blocked, failed_logins, locked_until, last_login_at)
      ON autohoster.users TO 'autohoster'@'localhost';
GRANT SELECT, INSERT, UPDATE ON autohoster.invites TO 'autohoster'@'localhost';
```

New rows always get `role = 'user'` and `max_sites = 0` from the column defaults; the
runtime account can't set or change `role` at all.

---

## 8. Project Layout

The folders exist in the repo (empty ones hold a `.gitkeep`). All Go code lives in
`backend/`; the HTMX frontend is server-rendered from `backend/internal/web/`, so there
is no separate frontend project. Every route is documented in
[`backend/ROUTES.md`](backend/ROUTES.md).

```
AutoHoster/
├── backend/
│   ├── ROUTES.md                     # every HTTP route: access level, inputs, responses
│   ├── cmd/autohoster/               # main.go: serve, executor, migrate, invite create, backup
│   ├── internal/
│   │   ├── cli/                      # subcommands, flags, exit codes
│   │   ├── config/                   # .env loading + validation, Secret type
│   │   ├── db/                       # sqlc output, connection setup
│   │   │   ├── migrations/           # goose SQL migrations
│   │   │   └── queries/              # .sql files for sqlc
│   │   ├── server/                   # chi router, handlers, middleware
│   │   ├── auth/                     # passwords, TOTP, sessions, CSRF, rate limiting, reset links
│   │   ├── authz/                    # roles, loadOwnSite, admin-only middleware
│   │   ├── accounts/                 # invites, sign-up, accounts page, profiles, archive/transfer
│   │   ├── audit/                    # audit log writer
│   │   ├── web/
│   │   │   ├── components/           # templ components (.templ), SVG sparklines
│   │   │   └── static/               # htmx.min.js, htmx-sse.js, tokens.css (variables), app.css (rules)
│   │   ├── webhook/                  # webhook listener + signature verification per git host
│   │   ├── poller/                   # git ls-remote polling loop
│   │   ├── executor/                 # job loop, pipeline orchestration
│   │   ├── monitor/                  # status checks + metrics sampling
│   │   ├── sitetypes/                # site type definitions, settings validation
│   │   │   └── templates/            # embedded Dockerfile templates per type
│   │   ├── runtime/                  # RuntimeAdapter + docker/compose/systemd/pm2
│   │   ├── gitops/                   # clone/fetch with deploy keys
│   │   ├── sitefs/                   # SITES_ROOT path resolution + validation
│   │   ├── sitefiles/                # uploads, file map listing, deletes (os.Root)
│   │   ├── sitedata/                 # persistent data folders (create, mount, measure size)
│   │   ├── ports/                    # port range settings + free-port assignment
│   │   ├── portproxy/                # built-in per-site port proxy (Phase 3 blue-green)
│   │   ├── secrets/                  # AES-256-GCM encryption of secrets at rest
│   │   └── backup/                   # `autohoster backup`: encrypted DB dump + data copy to NAS
│   └── test/
│       └── integration/              # tests against real MySQL + Docker (incl. cross-account 404 tests)
├── deploy/
│   ├── systemd/                      # autohoster-serve, autohoster-executor, backup timer units
│   ├── mysql/                        # schema accounts + column grants (§7)
│   └── dev/                          # compose.yaml for the local dev MySQL (never production)
├── .github/workflows/ci.yml          # lint, tests, govulncheck, build
├── .env.example                      # every setting, copy to .env (chmod 600)
├── Makefile                          # build, test, lint, vuln, tools, dev-db-up
├── PLANNING.md
├── ROADMAP.md
└── README.md
```

**Code style**
- Go naming: camelCase for unexported names, PascalCase where Go requires an exported
  name, Title case for types. Constants follow Go naming (Go has typed constants).
  Environment variable names are `AUTOHOSTER_UPPER_SNAKE`.
- Explicit types on variables (`var count int = 0`, not `count := 0`), so every
  variable's type is visible. golangci-lint's "omit the type" checks are turned off for this.
- CSS: only `var(--…)` in rules (§4.0).

---

## 9. Security

Security is a hard requirement. The dashboard can control containers, which is
equivalent to root on the host, so it is treated as a high-value target.

### 9.1 Network exposure
- Dashboard binds to **LAN / VPN only** by default (e.g. WireGuard or Tailscale for
  remote access). Never exposed directly to the internet.
- Webhook receiver runs on a **separate listener/port** that serves only
  `POST /hooks/{siteId}`, so it can be exposed without exposing the dashboard.
- Dashboard served over HTTPS (built-in TLS with the owner's certificate, TLS 1.2+,
  HSTS), or behind the owner's reverse proxy.
- If behind a reverse proxy: `X-Forwarded-For` is trusted **only** from the IPs listed
  in `AUTOHOSTER_TRUSTED_PROXIES`; otherwise rate limiting and the audit log could be
  fooled with a forged client IP.
- Host firewall (nftables/ufw) on the AutoHoster machine: the site port range accepts
  connections only from the owner's reverse proxy; dashboard port only from LAN/VPN;
  MySQL not reachable from outside. Docker bypasses ufw for published ports, so site
  containers publish on `127.0.0.1` or rules go in Docker's `DOCKER-USER` chain.

### 9.2 Authentication & sessions
- argon2id password hashing (64 MiB memory, 3 iterations, 4 threads, 16-byte salt).
- **TOTP 2FA mandatory from Phase 1** for every user.
- Login rate limiting per IP and per username; account lockout with backoff after
  repeated failures; generic "invalid credentials" message.
- Server-side sessions in MySQL: 256-bit random token, only its SHA-256 stored.
  Cookie: `__Host-session`, `Secure`, `HttpOnly`, `SameSite=Strict`, `Path=/`.
- Session ID rotated on login; idle timeout 30 min, absolute timeout 12 h; "log out
  all sessions" button.
- Re-authentication (password or TOTP) required for sensitive actions: delete site,
  change deploy key, change env vars, create invites, change a site limit, disable /
  delete / reset an account.
- **Passwords are never visible to anyone**, admins included: only the argon2id hash is
  stored, and neither the hash nor the TOTP secret is ever shown in the UI.
- **Sign-up rules** (invite link required, §4.5):
  - username `^[a-z0-9][a-z0-9_-]{2,31}$`, reserved names refused (`admin`, `root`,
    `autohoster`, `system`, …);
  - password 12–128 characters, no forced character classes (NIST SP 800-63B), checked
    against a bundled list of common/breached passwords **offline** (no external calls);
  - rate limits per IP on `/register` and invite checks.

### 9.3 Web hardening
- CSRF: per-session token sent by HTMX via `hx-headers`, checked on every non-GET,
  plus `Origin` header check, plus `SameSite=Strict`.
- Strict Content Security Policy, no inline scripts or styles:
  `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:;
  connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`.
- HTMX configured for CSP: `includeIndicatorStyles: false`, `allowEval: false`,
  `allowScriptTags: false`, `selfRequestsOnly: true`.
- Headers: `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`,
  `Permissions-Policy` locked down, `Cross-Origin-Opener-Policy: same-origin`.
- All output auto-escaped by templ; generic error pages (no stack traces).
- Request body size limits and server timeouts (`ReadHeaderTimeout`, etc.).

### 9.4 Input validation
- Repo URL: only `https://` and `ssh://` / `git@` forms; no `file://`, `ext::` or local paths.
- `folder_name`: strict regex + `filepath.Rel` containment check (see §3).
- Ports: always inside the configured port range, unique, never a deny-listed port
  (AutoHoster's own ports, MySQL, SSH, 80/443) — see §4.4.
- Branch names validated with `git check-ref-format`.

### 9.5 Command execution
- Never use a shell. Always `exec.CommandContext(ctx, "git", args...)` with an argument
  list and `--` before user-supplied values.
- Git run with `GIT_TERMINAL_PROMPT=0`, `-c protocol.file.allow=never`,
  `-c protocol.ext.allow=never`, and `GIT_SSH_COMMAND` pointing to a temp key file
  (`0600`, deleted after use) with `StrictHostKeyChecking=yes` and a managed
  `known_hosts`.
- Timeouts on every git/build command.

### 9.6 Docker & executor
- Only the executor can reach the Docker socket; put **docker-socket-proxy** in front of
  it and allow only the API calls needed.
- Site containers: non-root user where possible, `--cap-drop=ALL`,
  `--security-opt=no-new-privileges`, CPU/memory/PID limits, one Docker network per
  site, `--read-only` root filesystem where possible, no privileged mode, no host
  network, no bind-mounting the Docker socket into sites.

### 9.7 Data protection
- Secrets (deploy keys, webhook secrets, TOTP secrets, env vars) encrypted with
  AES-256-GCM in the application before they reach MySQL; master key outside the
  database (key file `0600` or env var). Secret values are never sent back to the browser.
- MySQL: separate least-privilege accounts for migrations and runtime (§7), the runtime
  account can't change `users.role`, TLS connection, bound to localhost/private
  network, all queries parameterised (sqlc).
- Logs scrubbed of secrets; configurable retention for logs and metrics.
- Encrypted backups of the database and master key (stored separately).

### 9.8 Auditing & supply chain
- Append-only audit log of logins (success/fail) and every action, with user, IP, time.
- Minimal dependencies; pinned versions in `go.sum`; `go mod verify`.
- `govulncheck` and `gosec` in CI; static assets vendored with checked hashes.
- No telemetry, no external CDNs or fonts, no outbound calls except to git hosts.

### 9.9 File uploads & deletes (sites without repo)
- **Traversal-proof file access:** every read/write/delete goes through Go's `os.Root`
  (Go 1.24+), opened at the site's folder. It refuses any path that would leave the
  folder, including via `..` or symlinks. On top of that, paths are validated:
  - relative only, no leading `/`, no `\`, no NUL or control characters, no `.` / `..`
    segments;
  - each segment ≤ 255 bytes, made of letters, digits, space and `. _ - ( ) +`;
  - total path ≤ 1 024 bytes, depth ≤ 16;
  - names starting with `.autohoster-` are reserved.
- **Never trust the browser:** file names, paths, sizes and MIME types sent by the
  browser are all re-checked server-side. Content type is not used for anything.
- **Limits:** per file (default 100 MiB), per upload (default 1 GiB), files per upload
  (default 5 000), enforced with `http.MaxBytesReader`. Uploads are streamed straight to
  disk with `r.MultipartReader()`, never buffered in memory. Free space on the NAS is
  checked first.
- **Atomic writes:** each file goes to a temp file in the same folder, is `fsync`ed, then
  renamed over the target. Replace-all uses a staging folder (§4.2.1).
- **Permissions:** files `0644`, folders `0755`, owned by the AutoHoster sites group.
  No execute bits, no symlinks created, special files (devices, FIFOs) rejected.
- **Files are data only:** AutoHoster never opens, executes, previews or serves uploaded
  files. Only the site's own container uses them after a Rebuild.
- **XSS:** file names in the table are auto-escaped by templ, so a file named
  `<script>.html` is shown as text.
- **Process separation:** uploads are written by the server process, which therefore
  needs write access to `SITES_ROOT` (via the sites group), but still has **no** Docker
  socket access.
- **Rate-limited and audited:** every upload (file count, total size, paths) and every
  delete (path, files removed) goes to the audit log with user and IP.
- Upload and delete endpoints refuse sites that have a repository, so git-managed
  folders can't be changed by hand.
- Optional later: `.zip` upload with zip-slip, zip-bomb and file-count checks.

### 9.10 Multi-user isolation
Other users are now partly untrusted: they can run their own code (build commands,
Custom Dockerfiles) on the AutoHoster machine. So, on top of §4.5 and §9.6:
- **Docker user-namespace remapping** (`userns-remap`): root inside a container is an
  unprivileged user on the host. Optionally **gVisor** (`runsc`) as the container runtime
  for extra kernel isolation.
- Containers **never mount the NAS**. A build only gets its own site folder as build
  context, so one user's build can't read another user's files.
- **Egress firewall** (`DOCKER-USER` chain): site containers can't reach the AutoHoster
  dashboard, MySQL, the Docker socket proxy, the NAS, or other sites' internal ports.
  Outbound internet is allowed (needed for `pip`/`npm` installs) and can be limited
  per site later.
- **Resource limits set by the admin**, not the user: default per-site CPU / memory /
  PID limits and max sites per user. Users can't raise them.
- **Docker Compose is admin-only** (or strictly validated): a compose file could ask for
  `privileged`, host mounts, host network, `cap_add` or devices. User compose files are
  rejected if they contain any of those.
- Image names include the site id (`site-{id}:…`); containers of different users never
  share networks or volumes.
- Users can't see other users' container names, ports in use or logs anywhere in the UI.

---

## 10. Phases / Milestones

The detailed build order for these phases, with a "Done when" check per step, is in
[`ROADMAP.md`](ROADMAP.md).

### Phase 1 — MVP
- [ ] Go module, `cmd/autohoster` with `serve` / `executor` / `migrate` / `invite create`
- [ ] MySQL connection (TLS), goose migrations, sqlc setup
- [ ] Security baseline: login with argon2id + mandatory TOTP, sessions, CSRF, CSP,
      security headers, rate limiting, audit log
- [ ] `tokens.css` + `app.css` with all values as CSS variables, plus the CSS lint test (§4.0)
- [ ] `SITES_ROOT` config + safe folder handling + NAS mount check (marker file)
- [ ] Accounts & roles (§4.5): `users.role` (MySQL-only), site ownership,
      `loadOwnSite` scoping on every route (admins too), cross-account 404 tests
- [ ] Invite links (admins create / revoke) + invite-only sign-up with mandatory 2FA;
      new accounts start with site limit 0
- [ ] Accounts page + user profile (admins): site limit, names and ports of the user's
      sites only, reset link, disable / enable, delete with delete-or-transfer
- [ ] MySQL accounts: separate migrate and runtime accounts, column grants without
      `role`, admin-delete trigger
- [ ] Multi-user isolation: userns-remap, container egress firewall, admin-set limits (§9.10)
- [ ] Admin tools on user profile: per-site usage + Start / Stop / Restart, Block new
      sites; delete account → sites stopped and moved to **Archived sites** (files kept),
      transfer archived sites to another account (§4.5)
- [ ] Persistent data folder per site on the server, mounted at `/data`, size shown (§3.1)
- [ ] `autohoster backup` + systemd timer: encrypted MySQL dump and persistent data to
      a NAS share (§3.2)
- [ ] Settings page (admins): port range stored in MySQL
- [ ] "Host a new site" form: optional repo URL, project name, folder name, optional port,
      site type dropdown with per-type settings; live + server-side checks, confirm step,
      then first deploy (§4.3)
- [ ] Site types with generated Dockerfiles: Static, Python — Gunicorn,
      Python — Uvicorn, Node.js, Custom Dockerfile (§6.1)
- [ ] Sites without repo: build from folder, Rebuild button, never auto-update
- [ ] Files panel for sites without repo: folder/file upload (merge / replace all),
      file map table (name, last uploaded, delete), upload hardening (§9.9)
- [ ] Edit/delete site
- [ ] Site list page (status, port, last update, commit) with 5 s refresh
- [ ] Site detail page with Check for update / Start / Stop / Restart
- [ ] Manual deploy: fetch → `docker build` → stop old / start new
- [ ] Status monitor (container state + HTTP health check) and metrics sampling
      (CPU, memory, network in Gbps, data size), needed for the admin usage view
- [ ] Deployment history + live log view (SSE)

### Phase 2 — Automatic Deploys & Metrics
- [ ] Webhook listener (separate port) with HMAC verification (GitHub first)
- [ ] Poller fallback
- [ ] Private repos via per-site deploy keys
- [ ] Encrypted env vars per site
- [ ] Sparkline graphs on the site page (last hour)
- [ ] PHP site type; automatic site type suggestion from repo contents

### Phase 3 — Zero Downtime
- [ ] Built-in port proxy per site (stable public port, internal container ports)
- [ ] Health checks + blue-green switch
- [ ] One-click rollback to previous image

### Phase 4 — More Runtimes
- [ ] Docker Compose site type
- [ ] Optional "run on host" (`systemd` / `pm2`) for Python and Node.js sites
- [ ] More site types as templates (Go, Ruby, Java, .NET)

### Phase 5 — Notifications
- [ ] Per-user notification settings, **user's choice**: e-mail and/or Discord
      (site down, deploy failed, site stopped by an admin, data size warning)
- [ ] E-mail: optional, opt-in address per user (stored only if the user enables it),
      admin configures SMTP in Settings
- [ ] Discord: user pastes a Discord webhook URL (encrypted at rest, never shown again)
- [ ] Notifications sent by a queue in the executor, with rate limiting so a flapping
      site doesn't spam

### Phase 6 — Multi-Host
- [ ] Executor as remote agent (outbound connection to server, mutual TLS)
- [ ] Assign sites to hosts
- [ ] Optional: gVisor runtime for user sites

---

## 11. Open Questions

- **Databases for hosted sites** (MySQL / Postgres / Redis per site?): to be discussed
  later.
- When an **owner deletes their own site**: remove its files and data, or archive it
  like a deleted account's sites?
- Git hosts to support: GitHub only, or also GitLab / Gitea?
- Will the webhook port be reachable from the internet, or LAN/VPN only (polling only)?
- Single server only for now, or multi-host early?
- Which other site types are needed beyond Static, Python (Gunicorn / Uvicorn),
  Node.js, PHP, Custom Dockerfile and Docker Compose?
