# Security

AutoHoster controls containers on your server, so a hole in it is a hole in the
server. This file has the threat model, what was checked for v0.1.0, and how to
report a problem. The design is in [`PLANNING.md` §9](PLANNING.md#9-security); the
server setup in [`deploy/README.md`](deploy/README.md).

## Reporting a vulnerability

Please don't open a public issue. Use **GitHub → Security → Report a vulnerability**
(a private advisory) on this repository, with the steps to reproduce it and the
version (`autohoster version`). Only the latest release gets fixes.

## What is protected

| Asset | Where |
|---|---|
| The server itself (root, Docker) | Only the executor talks to Docker, through a socket proxy; `serve` never does |
| Each user's sites: files, data folders, logs, settings | NAS share (files), `AUTOHOSTER_DATA_ROOT` (data), MySQL |
| Accounts: password hashes, 2FA secrets, sessions | MySQL (hashes only; secrets encrypted with the master key) |
| The master key and database passwords | `/etc/autohoster/.env` (root can change it, only the `autohoster` group can read it) |
| Backups | Encrypted with age to a key that is not on the server |
| Your LAN | Behind the server; containers must not reach it |

## Trust boundaries

- **Browser → dashboard:** the LAN/VPN only (firewall), HTTPS, a session per login.
- **Dashboard (`serve`) → MySQL:** a runtime account that can't change the schema or
  write the `admins` table.
- **`serve` → executor:** only through the `jobs` table; the executor checks each
  job again against the database.
- **Executor → Docker:** a socket proxy that allows only the calls it needs.
- **Port proxy → site containers:** the proxy owns the public site ports. It has no Docker
  access and refuses any target that isn't a loopback address.
- **Site containers → everything else:** one network per site, user-namespace
  remapping, all capabilities dropped, resource limits and an egress firewall.

## Threat model

### 1. An outsider

Someone with no account: on the internet, in front of your sites, or on your LAN
(a guest device, say).

| They try | What stops it |
|---|---|
| Reach the dashboard from the internet | It listens on the LAN/VPN only; the nftables rules drop other sources ([`deploy/firewall`](deploy/firewall)) |
| Guess a password | 2FA is required for everyone; argon2id; 10 tries a minute per IP, 5 per username; the account locks for 1, 2, 4… up to 15 minutes; the same message whether the user exists or not |
| Sign up | Invite only; 256-bit one-time links that expire; new accounts get a site limit of 0 |
| CSRF, clickjacking | Token on every form and htmx request, exact `Origin` check, `Sec-Fetch-Site`, `SameSite=Strict` cookies, `frame-ancestors 'none'` |
| XSS | templ escapes every value; strict CSP with no inline script or style; `nosniff` |
| Steal a session over the network | HTTPS (built in or your proxy), `Secure` + `HttpOnly` `__Host-` cookies, HSTS, only SHA-256 of the token stored |
| Attack the server through a hosted site | The site runs in its container (see 2); the egress firewall blocks the LAN, this server and cloud metadata addresses |
| Flood it | Body limits (413), per-route rate limits (429), server timeouts, at most 4 password hashes at once |

**What remains:** anyone on the dashboard's LAN/VPN range can reach the login page.
Keep that range small. The webhook port is the only part meant for the internet. It is
off by default and serves one route, `POST /hooks/{siteId}`: bodies up to 1 MiB, rate
limits per IP and per site, and an HMAC-SHA256 signature with a 256-bit secret per site,
compared in constant time. An unknown site and a wrong signature get the same `401`. All a
valid delivery can do is queue a deploy of the site's own branch.

### 2. A malicious invited user

Someone you gave an invite and a site limit. They can **run any code they like in
their containers**: that is what hosting means (the Custom Dockerfile type makes it
explicit).

| They try | What stops it |
|---|---|
| See or change another user's site | Every site route loads the site by id **and** owner; not found and not yours are the same `404`, admins included. Tested for every route ([`test/integration/access_test.go`](backend/test/integration/access_test.go), `admin_test.go`) |
| Reach admin pages | `404` unless the account has a row in `admins`, which only MySQL's root can write |
| Escape the site folder with uploads | Every path checked (no `..`, no absolute paths, a safe character set), written through `os.Root`, symlinks never followed, limits per file, per upload and on free space |
| Escape through a repository | `https`/`ssh` only, no redirects, no hooks, no submodules, fsck on; symlinks that leave the folder are left out of the build context |
| Read another user's secrets | Variables, deploy keys and webhook secrets are encrypted with the master key and bound to their site's row; pages show names and public keys only, behind re-authentication; they never reach a build, a log or an admin page |
| Escape the container | User-namespace remapping (root in the container is an unprivileged user on the host), `CAP_DROP ALL`, `no-new-privileges`, no Docker socket, memory/CPU/PID limits |
| Reach other sites, the LAN, MySQL, the dashboard, Docker | One Docker network per site with `icc=false`, and the egress firewall (checked with [`deploy/firewall/verify.sh`](deploy/firewall/verify.sh)) |
| Fill the disk or the job queue | Upload limits and a minimum of free space; one job per site at a time; 60 actions a minute |
| Attack the admin through names and logs | Everything they can write (site names, file names, labels, build output, container logs) is escaped; checked in a browser for v0.1.0, below |

**What remains:**

- **A kernel or Docker hole** breaks container isolation: containers share the host
  kernel. Keep the server updated (unattended-upgrades), and invite only people you
  would trust with a normal shell account.
- **Outbound internet** is open from containers, within the CPU and memory limits. A
  site can send spam or mine coins until you stop it (the admin usage page shows who
  uses what).
- **The data folder** has no quota yet: a site can fill `AUTOHOSTER_DATA_ROOT`. The
  profile page shows each site's data size.
- **Programs on the server itself** can reach a site's container directly on its loopback
  address, past the firewall. Containers and other machines can't.
- **Variables in the container:** the site's own code can read and print them (into its
  log, which its owner sees), and root on the server can read them with `docker inspect`.
- **Git probing from the server:** the "Check" and "Suggest" buttons run git on the
  server itself, so a user can point it at an `https://` or `ssh://` address on your
  LAN and learn whether something answers there (reached / not reached / timed out).
  It is limited to git's fixed requests, rate-limited, and shows nothing the host sent.
  It stays open because self-hosted git servers on the LAN are supported. An allow-list
  of git hosts is noted in the roadmap.

### 3. A stolen admin login

Someone who has an admin's password **and** 2FA, or a live admin session (an
unlocked laptop).

| They try | What stops it |
|---|---|
| Use a stolen session cookie for the big actions | Creating invites, changing limits, resetting, disabling or deleting accounts, moving archived sites and changing the port range all need a fresh re-authentication (password or 2FA code, valid 5 minutes) |
| Make more admins, or keep their access | Admins can only be added in MySQL; an admin account can't be reset, disabled or deleted from the dashboard |
| Read users' files, logs or settings directly | There are no admin routes for them: admins see names, ports and usage, and can start, stop and restart |
| Get into the server | `serve` has no Docker access and runs no program but `git` (with fixed arguments, no shell); nothing in the dashboard runs code on the host |
| Hide what they did | Every admin action goes to the audit log under the admin's name and IP |

**What remains:** an admin can still get at a user's data **indirectly**: reset the
account and log in as that user, or delete the account and move an archived site to
themselves. Both are loud: the user is logged out and can't log in any more, and the
audit log has the admin's entry. An admin can also host sites like any user. If an
admin login may be stolen:

1. Remove the row in MySQL (`DELETE FROM admins WHERE user_id = …`): it takes effect on
   the next request.
2. `autohoster reset create --username NAME` on the server, then set a new password
   and 2FA.
3. Read the audit log (`/audit`, and `audit_log` in MySQL) for what was done.

### Out of scope

Someone with root on the server or the MySQL root password controls everything.
Protect the `.env` file, the backup key (kept off the server) and SSH access.

## v0.1.0 security checks

Done on 2027-01-01 against commit `fb437fc` plus the Step 16 changes.

| Check | How | Result |
|---|---|---|
| Every route has its access level | `TestRoutesDocMatchesRouter` checks that `ROUTES.md` and the router list the same routes. `TestEveryRouteHasItsAccessLevel` then walks each one as an anonymous visitor, a user and an admin | 71 routes ✔ |
| Cross-account `404` | `TestSiteRoutesAre404ForOtherAccounts` covers every `{siteId}` route for another user and an admin. `TestOtherAccountsIDsAre404` covers deployments, sessions, and admin actions on a site under the wrong account. `TestNonAdminsGet404OnEveryAdminRoute` covers the admin routes | ✔ |
| Static analysis | `make lint` (golangci-lint with gosec and staticcheck): 0 issues. Each of the 64 `#nosec` and 3 `nolint` comments was reviewed, each with its reason in the code | ✔ |
| Known vulnerabilities | `make vuln` (govulncheck): no vulnerabilities found | ✔ |
| Dependencies | 15 modules in the binary, all direct ones on their latest release. Licenses: BSD, MIT, and MPL-2.0 (MySQL driver, unmodified), all compatible with AutoHoster's AGPL-3.0. No telemetry, no network calls of their own | ✔ |
| CSRF | A POST without a token: `403`, cross-site or same-origin. Tests: `internal/server/server_test.go`, `auth_test.go` | ✔ |
| XSS | In Chromium, payloads in invite labels (from the CLI and the admin form), file names, request paths and user agents that end up in the container log on the site page. No script ran, everything was shown as text | ✔ |
| CSP | No CSP violations and no page errors on any page, as a user and as an admin (including htmx polling and the log streams) | ✔ |
| Path traversal | `/static/../`, encoded `..%2f`, `%2e%2e`. Upload paths are covered by `sitefs` and `files_test.go` tests | all `404` / refused ✔ |
| Upload limits | 413 over the body limit; limits per file, per upload, on file count and on free space (`files_test.go`) | ✔ |
| Rate limits | Login: five wrong passwords, then `429` | ✔ |
| Sessions | `__Host-session` and `__Host-csrf` are `HttpOnly`, `Secure`, `SameSite=Strict`. After logging out, the old cookie is refused. Revoking another session ends it (`access_test.go`) | ✔ |
| Headers | CSP, `X-Frame-Options: DENY`, `nosniff`, `Referrer-Policy`, `Permissions-Policy`, COOP, CORP, `Cache-Control: no-store`, and HSTS over HTTPS | ✔ |
