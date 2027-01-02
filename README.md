# AutoHoster

A self-hosted dashboard that hosts and manages websites for you and the people you
invite. Give it a Git repository (or upload a folder), pick what kind of site it is, and
AutoHoster builds it, runs it in its own Docker container on its own port, and keeps it
up to date when the repository changes.

> **Status: Phase 1 is built; v0.1.0 is being prepared.** Steps 0–15 of
> [`ROADMAP.md`](ROADMAP.md) are done and the security review (Step 16) is in
> [`SECURITY.md`](SECURITY.md). The design is in [`PLANNING.md`](PLANNING.md), the HTTP
> API in [`backend/ROUTES.md`](backend/ROUTES.md).

---

## What it does

- **Git-based deploys:** add a repo, and AutoHoster clones it, builds it and starts it.
  New pushes are picked up by webhook or polling, or with **Check for update**.
- **Sites without Git:** leave the repo empty and **upload a folder or files** straight
  from the browser. A simple file table lists names and upload times, with a delete
  button per file. These sites never auto-update; you press **Rebuild**.
- **Site types:** Static site, Python (Gunicorn or Uvicorn), Node.js, PHP, Custom
  Dockerfile, Docker Compose. AutoHoster writes the Dockerfile itself for the common
  types, so your project doesn't need one.
- **Ports from a range:** the admin sets a port range; each site gets the next free port
  automatically (or a chosen one, checked before saving).
- **Start / Stop / Restart / Rebuild**, live container logs, build logs, deployment
  history and rollback.
- **Usage at a glance:** status, CPU, memory, network (Gbps), data size, uptime and
  restarts for every site, in a clean, compact Portainer-style dashboard.
- **Persistent data:** each site gets a data folder (mounted at `/data`) that survives
  updates, rebuilds and restarts.
- **Multiple accounts:**
  - people join through an **invite link** from an admin and start with a site limit of
    0 until an admin raises it;
  - each account sees and manages **only its own sites**;
  - admins see other users' site names, ports and usage (never their files) and can
    start, stop or restart a site that's causing problems;
  - the admin role can only be granted directly in MySQL.

Domains and HTTPS for the hosted sites are handled by your own reverse proxy, which
forwards each domain to the site's port.

---

## How it works

```
 Git host ──webhook/poll──▶ autohoster serve ──jobs (MySQL)──▶ autohoster executor ──▶ Docker
                            (HTMX dashboard)                    (git, build, run)        │
                                    │                                  │               site containers
                                  MySQL                       NAS (NFS): hosted/<site>        ▲
                                                                                              │
 Visitors ──▶ your reverse proxy ──▶ autohoster proxy (ports 8100–…) ─────────────────────────┘
```

- **`autohoster serve`**: the web dashboard and webhook receiver. It never touches
  Docker; every button just queues a job.
- **`autohoster executor`**: the only process with Docker access. It runs the jobs
  (clone, build, start, stop), checks health and collects usage numbers.
- **`autohoster proxy`**: owns the sites' ports and sends each one to the site's current
  container. A deploy starts the new version next to the old one and switches over when it
  is healthy, so visitors notice nothing.
- **Site source folders** live side by side on a NAS (`hosted/this`, `hosted/that`,
  …), mounted over NFS. Docker images, persistent site data and MySQL stay on the
  AutoHoster server's local disk.

---

## Tech stack

| Part | Choice |
|---|---|
| Backend | Go 1.27+ (chi, sqlc, goose, templ) |
| Database | MySQL 8.0+ |
| Frontend | Server-rendered HTML + HTMX, own small CSS (every value a CSS variable), no Node/npm |
| Containers | Docker, via the official Go SDK |
| Site storage | Any folder on the server, e.g. a mounted NAS share (`AUTOHOSTER_SITES_ROOT`) |

---

## Security & privacy

Security is a core requirement, since the dashboard controls containers:

- Dashboard on LAN / VPN only; webhooks on a separate port.
- Invite-only sign-up, **mandatory 2FA**, argon2id passwords, strict sessions, CSRF
  protection, strict Content Security Policy.
- Every site route checks ownership; other people's sites answer `404`, admins
  included.
- Admin role only settable in MySQL (a row in the `admins` table), enforced by MySQL
  privileges: AutoHoster's own database account can only read that table.
- Secrets (deploy keys, env vars, 2FA secrets) encrypted at rest.
- Sites isolated in their own containers, with user-namespace remapping, dropped
  capabilities, resource limits and an egress firewall.
- Uploads hardened against path traversal; files are never opened or served by the
  dashboard.
- No telemetry, no external CDNs or fonts, no e-mail address required.

Details: [`PLANNING.md` §9](PLANNING.md#9-security).

---

## Repository layout

```
AutoHoster/
├── backend/            # Go module: cmd/autohoster, internal/* packages, tests
│   └── ROUTES.md       # every HTTP route with inputs and responses
├── deploy/             # server guide (README), systemd units, firewall, MySQL, storage and Docker setup, dev MySQL
├── .env.example        # every setting; copy to .env
├── Makefile            # build, test, lint, vuln, dev database
├── PLANNING.md         # full design document
├── ROADMAP.md          # step-by-step build order
├── SECURITY.md         # threat model, release checks, reporting a vulnerability
└── README.md
```

---

## Roadmap

| Phase | Scope |
|---|---|
| 1 — MVP | Accounts & invites, site creation form, site types, Git and upload sites, start/stop/restart, status and usage, admin tools, persistent data, backups |
| 2 — Automatic deploys | Webhooks, polling, private repos, env vars, graphs, PHP |
| 3 — Zero downtime | Built-in port proxy, blue-green deploys, rollback |
| 4 — More runtimes | Docker Compose, run on host (systemd / PM2), more site types |
| 5 — Notifications | E-mail or Discord, each user's choice |
| 6 — Multi-host | Remote executor agents on more servers |

The step-by-step build order is in [`ROADMAP.md`](ROADMAP.md). Open questions
(databases for hosted sites, and more) are listed in
[`PLANNING.md` §11](PLANNING.md#11-open-questions).

---

## Installation

### What you need

- A Linux server with systemd and nftables (the guides use **Ubuntu 24.04**)
- **Docker 25** or newer, set up with user-namespace remapping
- **MySQL 8.0** or newer (8.4 LTS recommended) on the same server
- A folder for the sites, e.g. a NAS share mounted at `/mnt/nas/hosted`
- Go and `make` to build the binary (on the server or on your own machine: the binary
  is static, with no other files)
- Your own reverse proxy for the sites' domains. The dashboard itself should stay on
  your LAN or VPN

### Steps

Each step has its own guide with the exact commands:

1. **Storage:** create the `autohoster` user, mount the sites folder with its marker
   file, and create the data folder ([`deploy/storage`](deploy/storage/README.md)).
2. **MySQL:** the database and AutoHoster's two accounts, then
   `autohoster migrate` ([`deploy/mysql`](deploy/mysql/README.md) §1–2).
3. **Docker:** Docker with [`daemon.json`](deploy/docker/daemon.json)
   (`userns-remap`), plus the socket proxy that the executor uses
   ([`deploy/docker`](deploy/docker/README.md)).
4. **Binary and settings:** `make build`, then install `bin/autohoster` and
   `/etc/autohoster/.env`. Copy every value from [`.env.example`](.env.example), and
   generate the master key with `openssl rand -base64 32`
   ([`deploy/README.md`](deploy/README.md) §4).
5. **Firewall:** the nftables rules and their check script (§5). Run
   `deploy/firewall/verify.sh` before hosting anyone's site.
6. **TLS** for the dashboard: built in, or through your proxy (§6).
7. **systemd:** `autohoster-proxy`, `autohoster-serve`, `autohoster-executor`, the firewall unit and the
   nightly backup timer (§7–8).
8. **First account:** run `autohoster invite create --label me` and open the link. Set
   a password and scan the 2FA code. Then make yourself admin with one SQL statement
   ([`deploy/mysql`](deploy/mysql/README.md) §3).
9. **Port range:** on *Settings*, choose the ports the sites may use. Then invite
   people on *Accounts* and give them a site limit.
10. **Test restore:** restore a backup once on another machine
    ([`deploy/README.md`](deploy/README.md) §9), so you know it works before you need
    it.

To update, build the new binary, replace `/usr/local/bin/autohoster`, run
`autohoster migrate`, and restart `autohoster-serve` and `autohoster-executor`. Restarting
`autohoster-proxy` closes every site's port for about a second, so do that at a quiet time. Read [`SECURITY.md`](SECURITY.md)
for what AutoHoster protects against and what it doesn't.

---

## Development

Needs Go (the right version is downloaded automatically from `backend/go.mod`), `make`,
and Docker for the dev database.

```sh
cp .env.example .env && chmod 600 .env   # then fill in the values (dev: AUTOHOSTER_DB_TLS=skip-verify)
make check                               # lint, tests, vulnerability check, build
make dev-db-up                           # local MySQL on 127.0.0.1 (dev only)
make dev-db-accounts                     # database + AutoHoster's two MySQL accounts
./bin/autohoster migrate                 # create the tables
make test-integration                    # database tests against a throwaway MySQL (Docker)
./bin/autohoster serve                   # the dashboard on AUTOHOSTER_LISTEN_ADDR
./bin/autohoster executor                # builds and runs the sites (needs Docker, see below)
./bin/autohoster proxy                   # opens the sites' ports
./bin/autohoster invite create --label me   # one-time sign-up link for the first account
```

Make your account admin with one SQL statement afterwards
([`deploy/mysql/README.md`](deploy/mysql/README.md) §3); that page also shows
`autohoster reset create` for a lost password or 2FA device.

For a local dashboard set `AUTOHOSTER_BASE_URL=http://localhost:8080` and open exactly that
address (buttons and forms only work from the origin in `AUTOHOSTER_BASE_URL`).
`GET /healthz` on the same machine answers `ok` once MySQL is reachable and the sites
root contains the marker file `.autohoster-root`
([`deploy/storage/README.md`](deploy/storage/README.md) sets up the site folders on a real
server). The executor needs Docker behind docker-socket-proxy
([`deploy/docker/README.md`](deploy/docker/README.md)), and `./bin/autohoster proxy` running
next to it. After changing a `.templ` file or a
query, run `make generate` and commit the generated code.

For the real server (firewall, TLS, systemd units, nightly encrypted backups and the
restore procedure) follow [`deploy/README.md`](deploy/README.md).

Run `make help` for every target and `./bin/autohoster help` for the commands.

---

## License

AutoHoster is free software under the GNU Affero General Public License, version 3 only
([`LICENSE`](LICENSE), SPDX `AGPL-3.0-only`). It comes without any warranty.

In short: you may use, change and share it. If you share it, or let other people use a
changed version over a network, you must offer them the source of your version under the
same license. The sites you host with AutoHoster aren't affected.

Third-party parts keep their own licenses:
[`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md).
