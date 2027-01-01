# AutoHoster — HTTP Routes

Every route the backend serves, with its inputs and what it returns.
See `../PLANNING.md` for the design behind them (section numbers like §4.5 refer to it).

---

## 0. Conventions

### Listeners

| Listener | Default bind | Serves |
|---|---|---|
| **Dashboard** | LAN / VPN address, HTTPS | Everything in §1–§7 |
| **Webhook** | Separate port, may be exposed to the internet | Only §8 (`POST /hooks/{siteId}`) |

The executor has **no HTTP routes**. The server and the executor talk only through
MySQL (the `jobs` table).

### Access levels

| Level | Meaning |
|---|---|
| `public` | No session needed |
| `pending` | Half-finished login / sign-up / reset (password step done, 2FA step not yet), kept in the `auth_flows` table and the `__Host-flow` cookie |
| `user` | Logged-in account, any role |
| `admin` | Logged-in account with a row in the `admins` table (set only by hand in MySQL). **Anyone else gets `404`**, so admin routes look like they don't exist |
| `reauth` | Also needs a re-authentication within the last 5 minutes (see `POST /reauth`) |
| `signed` | Webhook HMAC signature, no session |

### Site ownership

- Every route with `{siteId}` under `/sites/…` loads the site with
  `loadOwnSite(ctx, siteId)` (`WHERE id = ? AND owner_id = ?`), **for admins too**.
- Not found **and** not yours both answer **`404`**. Nobody can tell whether a site
  belongs to someone else.
- Admins reach other users' sites **only** through `/admin/accounts/{userId}/sites/…`
  (usage + start/stop/restart, §6).

### Requests

- All IDs (`{siteId}`, `{userId}`, …) are positive integers. Anything else is `404`.
- `GET` never changes anything.
- Every non-`GET` request needs:
  - the CSRF token in the `X-CSRF-Token` header (HTMX sends it via `hx-headers`) or a
    `csrfToken` form field;
  - an `Origin` header matching the dashboard's own origin.
  Missing or wrong → `403`.
- Bodies are `application/x-www-form-urlencoded`, except file uploads
  (`multipart/form-data`) and webhooks (`application/json`).
- Default body limit 64 KiB (uploads and webhooks have their own limits).
- Field names are camelCase.

### Responses

The dashboard is server-rendered HTML with HTMX:

| Kind | When | Body |
|---|---|---|
| **Page** | Normal browser request | Full HTML document |
| **Fragment** | Request has `HX-Request: true` | Only the piece of HTML being swapped |
| **Redirect** | After a successful create / login / delete | `303 See Other` + `Location`; for HTMX requests `200` + `HX-Redirect` header |
| **SSE stream** | Live logs | `text/event-stream` |

Common status codes:

| Code | Meaning |
|---|---|
| `200` | OK (page or fragment) |
| `202` | A job was queued (start, stop, deploy, …); the fragment shows the new state |
| `303` | Redirect after success |
| `400` | Action doesn't apply to this site (e.g. *Check for update* on a site without repo) |
| `401` | Re-authentication needed: the "Confirm it's you" page (htmx requests also get `HX-Trigger: reauthRequired`) |
| `403` | CSRF/Origin check failed, site limit reached, or new sites blocked |
| `404` | Not found, not yours, or admin route for a non-admin |
| `409` | Conflict: another job is running for this site, port just taken, range change blocked |
| `413` | Upload or body too large |
| `422` | Validation failed: the form fragment comes back with an error next to each bad field |
| `429` | Rate limited (`Retry-After` header) |
| `507` | Not enough free space on the NAS for an upload |

- Error pages are generic, never stack traces.
- Toast messages are sent with `HX-Trigger: {"toast": "…"}`.
- Every state-changing route writes an **audit log** entry (who, what, site, IP).

### Security headers on every response

`Content-Security-Policy` (strict, no inline scripts/styles),
`Strict-Transport-Security` (only when `AUTOHOSTER_BASE_URL` is https),
`X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`,
`Referrer-Policy: same-origin` (not `no-referrer`: that makes browsers send `Origin: null` on form posts, which the CSRF check refuses), `Permissions-Policy`, `Cross-Origin-Opener-Policy`,
`Cross-Origin-Resource-Policy`, `Cache-Control: no-store` on everything except `/static/*`.

Every page sets the `__Host-csrf` cookie (`Secure`, `HttpOnly`, `SameSite=Strict`) if the
browser doesn't have it yet. Every client IP (IPv6: per /64) is limited to 10 requests/s
(bursts of 60); over that → `429` with `Retry-After`.

---

## 1. Public & authentication

### `GET /login` — `public`
Login page. Already logged in → `303 /`.

### `POST /login` — `public` · rate-limited per IP and username
| Field | Type | Rules |
|---|---|---|
| `username` | string | required |
| `password` | string | required |

- **Success:** creates a short-lived `pending` state (5 min) → `303 /login/2fa`.
- **Failure:** `422` login page with the generic message "Invalid username or password."
  Same message and timing whether the user exists or not.
- Locked account → same generic message. Five failures (wrong passwords and wrong 2FA
  codes) lock the account for 1 minute, then 2, 4, 8, up to 15 minutes.
- Too many attempts → `429` with `Retry-After` (10 a minute per IP, 5 a minute per username).
- Already logged in → `303 /`.

### `GET /login/2fa` — `pending`
TOTP code form. No valid login step → `303 /login`.

### `POST /login/2fa` — `pending` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `code` | string | 6 digits |

- **Success:** new session (`__Host-session` cookie, ID rotated) → `303 /`.
- **Failure:** `422` form with "Invalid code." A code works only once (the last used
  time step is stored). After 5 wrong codes, or after 5 minutes, the pending state is
  dropped → `422` login page ("Too many wrong codes. Log in again." or "This step has
  expired. Start again.").

### `POST /logout` — `user`
Deletes the session → `303 /login`.

### `POST /reauth` — `user` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `password` | string | either `password` … |
| `code` | string | … or a 6-digit TOTP `code` |
| `next` | string | where to go afterwards: a path on this dashboard (anything else → `/`) |

- **Flow:** a `reauth` route without a fresh confirmation answers `401` with the
  "Confirm it's you" page, whose form posts here with `next` set to the page the action
  came from. Plain forms, no script: after confirming, the person repeats the action.
- **Success:** marks the session as re-authenticated for 5 minutes → `303 {next}`.
- **Failure:** `422` form with "Wrong password or code." Rate-limited per account.

### `GET /register?invite={token}` — `public`
- Valid invite → sign-up page (shows the invite label and expiry).
- No invite → `404` "AutoHoster is invite-only. Ask an admin for an invite link."
- Invalid / used / expired / revoked invite → `404` "This invite link is not valid"
  (same page for every invalid case).
- Already logged in → `409` "Log out first to use this link." (same for `/reset`).

### `POST /register/check/username` — `public` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `invite` | string | must be valid, else `404` |
| `username` | string | |

Returns a fragment: "✔ available" or the error (format, reserved, taken).

### `POST /register` — `public` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `invite` | string | valid invite token |
| `username` | string | `^[a-z0-9][a-z0-9_-]{2,31}$`, not reserved, not taken |
| `password` | string | 12–128 chars, not on the common-password list |
| `passwordRepeat` | string | equals `password` |

- **Success:** creates the account with `status = 'setup'`, `max_sites = 0` →
  `pending` state → `303 /register/2fa`.
- **Failure:** `422` form with errors. Invalid invite → the invalid-invite page.
- The invite is only used up when 2FA is confirmed. If two people start with the same
  invite, the first to confirm wins; the other's half-made account is deleted.

### `GET /register/2fa` — `pending`
2FA setup page: QR code (SVG, generated server-side), the secret as text for manual
entry, and a code field.

### `POST /register/2fa` — `pending`
| Field | Type | Rules |
|---|---|---|
| `code` | string | 6 digits, valid for the new secret |

- **Success:** account → `active`, invite marked used, session created → `303 /`.
- **Failure:** `422` with "Invalid code." Expired step → `404` "Open your invite link again".
- Unfinished sign-ups are deleted after 1 hour.

### `GET /reset?token={token}` — `public`
Account reset page (from a reset link made by an admin, or on the server with
`autohoster reset create --username NAME`, which also works for admins). Making the link
clears the password and 2FA and ends every session at once. Invalid/expired/used →
`404` "This reset link is not valid".

### `POST /reset` — `public` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `token` | string | valid reset token |
| `password` | string | 12–128 chars, not common |
| `passwordRepeat` | string | equals `password` |

**Success:** password set → `pending` → `303 /reset/2fa`. **Failure:** `422`.

### `GET /reset/2fa` · `POST /reset/2fa` — `pending`
Same as `/register/2fa`. On success the reset token is used up, all old sessions are
gone, and a new session is created → `303 /`.

### `GET /static/{file}` — `public`
Embedded assets (`htmx.min.js`, `htmx-sse.js`, `app.js`, `tokens.css`, `app.css`), served only under
their content-hashed names (e.g. `app.3f2a1b9c0d4e5f60.css`; the plain name is `404`).
`Cache-Control: public, max-age=31536000, immutable`, `ETag`. Unknown → `404`. No cookies.

### `GET /healthz` — `public` (this machine only)
Only for requests straight from the loopback address without `X-Forwarded-For` /
`Forwarded` (anything else gets `404`, as if the route didn't exist).
`200 text/plain` `ok` when MySQL is reachable and the marker file `.autohoster-root`
exists in the sites root, otherwise `503` with a one-word reason (`db`, `nas`). No other details.

---

## 2. Sites — list & create (`user`)

### `GET /` — `user`
Site list page with the logged-in account's **own** sites only (admins too).

### `GET /sites/rows` — `user`
Table body fragment, polled every 5 s.

| Query | Type | Rules |
|---|---|---|
| `sort` | string | `name` \| `status` \| `port` \| `type` \| `lastUpdate` \| `cpu` \| `memory` \| `uptime` (default `name`) |
| `dir` | string | `asc` \| `desc` |
| `q` | string | optional filter on name, ≤ 64 chars |
| `status` | string | optional: `up` \| `down` \| `deploying` \| `stopped` \| `unknown` |

Returns `<tr>` rows plus the summary bar as an out-of-band swap (inside a `<template>`,
because it can't stand in a `<tbody>`).

### `GET /sites/new` — `user`
"Host a new site" form. If the site limit is reached or new sites are blocked, the page
shows the reason and the form is disabled. **Admins have no site limit** (their own
account can't be changed from the dashboard).

### `GET /sites/new/type-fields?siteType={siteType}` — `user`
Fragment with the settings for one site type, pre-filled with defaults.
`siteType`: `static` \| `python_gunicorn` \| `python_uvicorn` \| `nodejs` \| `php` \|
`custom_dockerfile` \| `compose`. `compose` is not available yet (Phase 4): `422`.

### `POST /sites/new/check/{field}` — `user` · rate-limited
Live check of one field while typing. `{field}`: `repoUrl` \| `name` \| `folderName` \|
`port` \| `typeSettings`. Body: the whole form (same fields as `POST /sites`), so checks
can depend on each other.

Returns a fragment with "✔ …" (e.g. "reachable · branch main", "next free port 8106")
or the error. `repoUrl` runs `git ls-remote` (15 s timeout, stricter rate limit:
20/min per account; the other checks 120/min). `ssh://` and `git@host:path` URLs are
checked with the form's deploy key (`draftKeyId`).

### `POST /sites/new/check` — `user`
Runs **all** checks on the whole form.
- **All OK:** `200` confirmation fragment with the final values, including the port that
  will be used, and a one-time `confirmToken` (valid 10 min, bound to these values).
- **Errors:** `422` fragment listing the errors · `403` site limit reached / new sites
  blocked · `429` rate limit.

### `POST /sites/new/deploy-key` — `user` · rate-limited
Generates an Ed25519 key pair for a private repo **before** the site exists.
Returns a fragment with the **public** key and a hidden `draftKeyId`. The private key is
kept encrypted server-side for 1 hour, bound to the account, and moves to the site when
it is created.

### `POST /sites/new/suggest-type` — `user` · rate-limited
Looks at the repository's file list (a clone without file contents, thrown away
afterwards; 15 s and 64 MiB at most) and at its `Dockerfile`, `package.json` and
`requirements.txt`. Body: the whole form. Returns a fragment with the site type dropdown
and its settings: pre-filled with the suggestion and the reason for it, or unchanged with
the reason there is none. Shares the 20/min limit of the repository check.

### `POST /sites` — `user`
Creates the site. All checks run again inside one transaction (site limit, block flag,
names, folder, port lock).

| Field | Type | Required | Rules |
|---|---|---|---|
| `confirmToken` | string | yes | from `POST /sites/new/check`, values must match (HMAC over the account id, every form value and the resolved port and branch) |
| `confirmedPort` · `confirmedBranch` | string | yes | hidden, from the confirmation: the port and branch that were checked |
| `repoUrl` | string | no | empty = no repo; else public `https://`, or `ssh://` / `git@host:path` with a deploy key; no password in the URL, ≤ 512 chars, reachable |
| `name` | string | yes | 1–64 chars, letters/digits/space/`-`/`_`, unique per owner |
| `folderName` | string | yes | `^[a-z0-9][a-z0-9-]{0,62}$`, unique on the NAS, NAS mounted |
| `port` | int | no | empty = auto; else inside the range, free, not deny-listed |
| `siteType` | string | yes | see `type-fields` |
| *type settings* | | per type | see table below |
| `branch` | string | no | default: repo's default branch; `git check-ref-format` |
| `healthCheckPath` | string | no | starts with `/`, ≤ 255 chars, default `/` |
| `dataMountPath` | string | no | absolute container path, default `/data` |
| `autoDeploy` | bool | no | default `true`; forced `false` without repo |
| `pollInterval` | string | no | seconds between looks for new commits: `60`, `300` (default), `900`, `3600`; `0` = never (webhook only). Only used with `autoDeploy` |
| `draftKeyId` | string | no | from `POST /sites/new/deploy-key`; needed for an SSH address, ignored for https |

Type settings (only the ones for the chosen type are read):

| Field | Types | Rules |
|---|---|---|
| `webRoot` | static, php | relative path inside the folder |
| `buildCommand` | static, nodejs | optional, safe command chars only (§6.1), ≤ 256 |
| `outputDir` | static | relative path, default `dist` (only with a build command) |
| `pythonVersion` | python_* | from the fixed list |
| `requirementsFile` | python_* | relative path, default `requirements.txt` |
| `app` | python_* | `^[A-Za-z_][A-Za-z0-9_.]*:[A-Za-z_][A-Za-z0-9_]*$` |
| `workers` | python_* | 1–32 |
| `nodeVersion` | nodejs | from the fixed list |
| `installCommand` | nodejs | safe command chars, default `npm ci` |
| `startCommand` | nodejs | safe command chars, default `npm start` |
| `phpVersion` | php | from the fixed list |
| `composerInstall` | php | bool |
| `dockerfilePath` | custom_dockerfile | relative path, default `Dockerfile` |
| `composeFile` | compose | relative path, default `compose.yaml` (admins only) |
| `composeService` | compose | `^[a-z0-9][a-z0-9_.-]{0,62}$` |
| `composePort` | compose | 1–65535 |

- **Success:** site row inserted, folder created, first `deploy` job queued (sites with
  a repository only) → `303` to `/sites/{siteId}?notice=created`. A site without a
  repository gets no deploy: put its files in the folder, then press **Rebuild**. The
  container port comes from the site type (it is not a form field).
- `403` limit reached / blocked · `409` port just taken · `422` invalid or
  `confirmToken` mismatch.

---

## 3. One site (`user`, own sites only)

### `GET /sites/{siteId}` — `user`
Site detail page: header with status and buttons, usage tiles, info block, Files panel
(sites without a repository), deployments, live container log, activity.

### `GET /sites/{siteId}/status` — `user`
Fragment: status pill + action buttons (enabled/disabled by state). Polled every 5 s.

### `GET /sites/{siteId}/metrics?range={range}` — `user`
`range`: `1h` (default; anything else counts as `1h`) \| `24h` \| `7d`. Fragment: tiles
for CPU (100 % = one core, with the limit), memory (with the limit), network rx/tx
(Gbps), data size, health check time, uptime and restarts, with inline SVG sparklines
(60 points over the range, gaps where the site wasn't running). Polled every 15 s.
Numbers older than 2 minutes are shown as "—". Read from MySQL only (the executor's
monitor writes them).

### `GET /sites/{siteId}/activity?page={n}` — `user`
Fragment: this site's audit entries (including admin start/stop/restart).

### `GET /sites/{siteId}/dockerfile` — `user`
Fragment: the Dockerfile that is built (generated or custom), escaped, in a `<pre>`.

### `GET /sites/{siteId}/edit` — `user`
Edit form: same fields as create, `folderName` read-only.

### `POST /sites/{siteId}` — `user` (+ `reauth` when changing repo URL or branch)
Updates the site (plain form post). Same fields and rules as `POST /sites`, minus
`folderName` and `confirmToken`; `port` is required and `branch` is required for sites
with a repository.
- Repository URL or branch change → deploy queued. Site type / type settings / health
  path / data path change → rebuild queued (if the site was ever deployed). Port change
  → `start` job queued (if deployed and not stopped): it moves the running site's port without a restart.
- Changing to an SSH address needs the site's deploy key first (`422`; see *Automatic
  deploys* below).
- Adding a repository to a site without one, or removing it, is **not possible yet**
  (`422`).
- `303` to `/sites/{siteId}?notice=saved` · `401` password needed · `409` port taken,
  name taken or job waiting · `422` invalid.

### `GET /sites/{siteId}/delete` — `user`
Confirmation page: says what happens and asks for the site's name.

### `POST /sites/{siteId}/delete` — `user` + `reauth`
| Field | Type | Rules |
|---|---|---|
| `confirmName` | string | must equal the site's name |

**Archives** the site (decision of Step 11, PLANNING §11): owner removed (the former
owner's username is kept for admins), port released, status `archived`, and a `remove`
job queued that removes the container, network and images. The site folder, the data
folder and the folder name are **kept**. → `303` to `/?deleted=1`. `422` wrong name.

### Actions — all `user`, all return `202` + status fragment (with a message)

| Route | Applies to | Does |
|---|---|---|
| `POST /sites/{siteId}/check` | sites **with** repo | `git ls-remote` (in `serve`); new commit → deploy queued, else fragment "Already up to date (`abc1234`)" (`200`) |
| `POST /sites/{siteId}/rebuild` | sites **without** repo | Build from current folder contents, then restart |
| `POST /sites/{siteId}/start` | all | Start container (clears `stopped_by_admin`). A site that was never built (no healthy deployment: new, or transferred from the archive) is built first: deploy (with repo) or rebuild (without), message "Not built yet: build queued…" |
| `POST /sites/{siteId}/stop` | all | Close the port and stop the container |
| `POST /sites/{siteId}/restart` | all | Restart without rebuilding (never built: as Start). If variables or limits changed, a new container takes over without a gap |

No body. `400` if the action doesn't apply, `409` if a job for this site is already
waiting or running (one at a time), `429` rate limit (60/min per account).

### Deployments

| Route | Input | Returns |
|---|---|---|
| `GET /sites/{siteId}/deployments?page={n}` | `page` ≥ 1 | Fragment: deployments table (20 per page) |
| `GET /sites/{siteId}/deployments/{deploymentId}/logs` | — | Fragment: stored build log lines |
| `GET /sites/{siteId}/deployments/{deploymentId}/logs/stream?after={lineId}` | — | **SSE** while the build runs: `event: line` (`data:` an escaped `<div>` line), then `event: done` (`data:` the final status). At most 8 streams per account, 30 min each |
| `POST /sites/{siteId}/deployments/{deploymentId}/rollback` | — | `202` + status fragment: a new deployment with that one's image is queued (trigger `rollback`), and a stopped site is started. `400` if the image is no longer kept (the newest 3 are) or already runs, `409` if a job is open, `429` as for the actions |

### `GET /sites/{siteId}/logs/stream?tail={n}` — `user`
**SSE** of the container's stdout/stderr. `tail`: 0–500 (default 100; anything else
`400`). Events: `event: line` with an `id:` (the line's id) and `data:` an escaped
`<div>` line ("05:10:31  text", stderr and AutoHoster's own notes styled apart). After
a reconnect the browser's `Last-Event-ID` makes it go on after the last line it got
(no tail). The stream runs until the page is closed or 30 min (the browser reconnects);
"The container is not running." is shown while it's stopped.
`serve` never reads Docker: opening the stream sets a `log_watches` row (refreshed every
15 s, valid 45 s); while it's valid the executor follows the container and writes the
lines to `container_logs`. Lines are deleted 5 min after nobody watches and after 1 h at
the latest; at most 5 000 per site and 100 a second are kept. Shares the limit of 8
streams per account with the build logs.

### Env vars — `user` + `reauth`

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /sites/{siteId}/env` | user + reauth | `done` (notice) | Page: variable **names only**, a form to add one, the site's buttons |
| `POST /sites/{siteId}/env` | user + reauth | `name` (`^[A-Z_][A-Z0-9_]{0,63}$`, not `PORT`), `value` (≤ 4 KiB) | `303` → `/env?done=set`; `422` page with the error. Value encrypted, never returned |
| `POST /sites/{siteId}/env/delete` | user + reauth | `name` | `303` → `/env?done=delete`; `422` unknown name |

At most 100 variables per site. The container gets them when it is created, so a change
works after the next restart or deploy. Builds never see them.

### Automatic deploys: webhook & deploy key

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /sites/{siteId}/automation` | user | — | Page: automatic deploys on/off, last look for commits and its error, webhook address and last delivery, **public** deploy key |
| `POST /sites/{siteId}/webhook/rotate` | user + reauth | — | `200` the page with the new secret, shown **once**; the old one stops working. `400` site without repository |
| `POST /sites/{siteId}/deploy-key/rotate` | user + reauth | — | `200` the page with the new **public** key; the old one is gone. `400` site without repository |

---

## 4. Files — sites without repo only (`user`, own sites)

All return `400` for sites that have a repository, and `404` for another account's
site.

### `GET /sites/{siteId}/files?page={n}` — `user`
Fragment: the whole Files panel (upload form, "files changed since last build" banner,
file map with name, last uploaded and a delete button). Folders first, contents
indented below their folder, 1 000 rows per page. Names only (`Lstat`); files are never
opened. Links show as "→ (link)" and are never followed.

### `POST /sites/{siteId}/files` — `user` · rate-limited (60/min per account)
`multipart/form-data`, streamed to disk, CSRF token in the `X-CSRF-Token` header (the
body is never parsed as a form). This route has its own body limit and a 60-minute
deadline instead of the global ones.

| Part | Type | Rules |
|---|---|---|
| `mode` | string | `merge` (default) \| `replace` |
| `stripTopFolder` | bool | `true` = an upload that is one folder (`mysite/…`) lands without that folder's name (the form ticks it) |
| `rebuildAfter` | bool | `true` = queue a rebuild afterwards |
| `files` | file, repeated | each file's **file name is its relative path** (`mysite/css/a.css`, from `webkitRelativePath`; `app.js` sets it). Read from the raw `Content-Disposition`, then checked per §9.9 |

Limits (`.env`, defaults): `AUTOHOSTER_UPLOAD_MAX_FILE_MB` 100,
`AUTOHOSTER_UPLOAD_MAX_TOTAL_MB` 1024, `AUTOHOSTER_UPLOAD_MAX_FILES` 5000, and
`AUTOHOSTER_UPLOAD_MIN_FREE_MB` 1024 that must stay free on the NAS.

All files go into a staging folder first; only when every file has arrived and passed
the checks are they moved into the site folder. **Any refusal changes nothing**, in both
modes.

- **Success:** `200` panel + "Uploaded 12 files (3.1 MiB)" (+ "rebuild queued", or why
  not).
- `409` another upload/delete of the site is running, or a build of it is running ·
  `413` a file, the upload or the file count is too large · `422` refused paths (the
  panel lists up to 25 with the reason), a file/folder clash, or no files · `507` not
  enough space on the NAS.

### `POST /sites/{siteId}/files/delete` — `user` · rate-limited
| Field | Type | Rules |
|---|---|---|
| `path` | string | relative path, same rules as uploads, not the site folder itself |

- **Success:** `200` panel + "Deleted css/ (12 files)". A path that is already gone also
  answers `200` ("… was already gone").
- `409` like uploads · `422` invalid path.

---

## 5. My account (`user`)

### `GET /account` — `user`
Page: username, role (read-only), site limit, 2FA status, active sessions,
notification settings (Phase 5).

### `POST /account/password` — `user`
| Field | Type | Rules |
|---|---|---|
| `currentPassword` | string | must match |
| `newPassword` | string | 12–128 chars, not common |
| `newPasswordRepeat` | string | equals `newPassword` |

`303 /account?done=password` (notice on the page); all **other** sessions are logged out.
`422` page with field errors. Rate-limited per account.

### `POST /account/2fa/reset` — `user` + `reauth`
Starts 2FA re-enrollment → page with a new QR code and secret. The old secret keeps
working until the new one is confirmed. Without a fresh re-authentication → `401`.

### `POST /account/2fa/confirm` — `user`
| Field | Type | Rules |
|---|---|---|
| `code` | string | 6 digits, valid for the new secret |

`303 /account?done=2fa` → new secret active, other sessions logged out. `422` invalid
code. Nothing in progress → `303 /account`.

### `POST /account/sessions/{sessionPublicId}/revoke` — `user`
Ends one of the user's own sessions (`sessionPublicId` is a random public ID, not the
token) → `303 /account?done=session`. Unknown or not yours → `404`.

### `POST /account/sessions/revoke-all` — `user`
Ends all sessions except the current one → `303 /account?done=sessions`.

### `POST /account/notifications` — `user` · Phase 5
| Field | Type | Rules |
|---|---|---|
| `emailEnabled` | bool | |
| `email` | string | required if `emailEnabled`; stored only then |
| `discordEnabled` | bool | |
| `discordWebhookUrl` | string | `https://discord.com/api/webhooks/…` only; encrypted, never shown again |
| `events` | string, repeated | `siteDown` \| `deployFailed` \| `stoppedByAdmin` \| `dataSizeWarning` |

`200` toast · `422` invalid.

### `GET /audit` — `user`
Audit log page.

| Query | Type | Rules |
|---|---|---|
| `page` | int | ≥ 1 |
| `action` | string | optional filter |
| `siteId` | int | optional, own sites only *(not built yet: comes with sites)* |
| `from`, `to` | date | optional, UTC *(not built yet)* |

50 entries a page, newest first.

Users see their own entries (including admin actions on their sites). Admins
additionally see account-level events (§4.5), never file paths of others' sites.

---

## 6. Admin (`admin`, everyone else gets `404`)

### Accounts & invites

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /admin/accounts` | admin | query `filter` = `all` \| `waiting` (limit 0) \| `disabled`; `done` (notice) | Page: newest 200 invites (label, created, created by, expires, status) + account list (username, role, status, sites / limit, ⚑ waiting, blocked, last login, registered) |
| `POST /admin/invites` | admin + reauth | `label` (≤ 100, optional), `validDays` (1–30, default 7) | `200` Accounts page showing the invite link **once**; `422` with field errors |
| `POST /admin/invites/{inviteId}/revoke` | admin | — | `303` → `/admin/accounts?done=revoked`; `409` if already used or revoked; `404` unknown |

### User profile

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /admin/accounts/{userId}` | admin | `done` (notice) | Profile page: account info, actions (none for admins), usage table (name, port, status, CPU, memory, net Gbps, data size, uptime, restarts). **Nothing else about the sites** |
| `GET /admin/accounts/{userId}/sites/rows` | admin | — | Fragment: the usage rows (same columns as the profile, with ⚠ for down, CPU or memory ≥ 90 % of the limit, 3+ restarts), polled every 5 s; `404` unknown account |
| `POST /admin/accounts/{userId}/limit` | admin + reauth | `maxSites` (0–1000) | `303` → profile `?done=limit`; `422` profile with the field error |
| `POST /admin/accounts/{userId}/block` | admin | `blocked` = `true` \| `false` | `303` → profile `?done=blocked` / `unblocked`; `400` other values |
| `POST /admin/accounts/{userId}/reset` | admin + reauth | `confirm=yes` | `200` profile with a one-time **reset link** (shown once, valid 24 h); password and 2FA cleared, user logged out everywhere; `422` without `confirm` |
| `POST /admin/accounts/{userId}/disable` | admin + reauth | `confirm=yes` | `303` → profile `?done=disabled`; all the user's sessions and half-finished logins ended; sites keep running; `422` without `confirm` |
| `POST /admin/accounts/{userId}/enable` | admin | — | `303` → profile `?done=enabled`; lockout cleared |
| `POST /admin/accounts/{userId}/delete` | admin + reauth | `confirmUsername` (must match, spaces around it ignored) | `303` → `/admin/accounts?done=deleted`: in one transaction all its sites are **archived** (no owner, port released, a `remove` job each; folder, data folder and folder name kept) and the account is removed (its sessions end). `422` profile with "The username doesn't match" |

All account actions on an **admin** account → `404` (admins are managed in MySQL), as
are unknown ids, unfinished sign-ups and malformed ids (`0`, `01`, `abc`).
Every admin action is written to the audit log as the **admin's** entry (their IP),
with the account's username in the details, so the account never sees an admin's IP:
`invite_create`, `invite_revoke`, `account_limit`, `account_block`, `account_unblock`,
`account_disable`, `account_enable`, `reset_link_create`, `admin_site_start`,
`admin_site_stop`, `admin_site_restart`, `account_delete` (with the number of archived
sites), `site_transfer` (site, former owner, account, port).

### Other users' sites — usage & control only

| Route | Access | Input | Returns |
|---|---|---|---|
| `POST /admin/accounts/{userId}/sites/{siteId}/start` | admin | — | `202` updated usage row; clears `stopped_by_admin` |
| `POST /admin/accounts/{userId}/sites/{siteId}/stop` | admin | — | `202` updated usage row; sets `stopped_by_admin` |
| `POST /admin/accounts/{userId}/sites/{siteId}/restart` | admin | — | `202` updated usage row; clears `stopped_by_admin` |

- `{siteId}` must belong to `{userId}`, and `{userId}` must be a user (not an admin),
  else `404`.
- `409` (the row with a message) if a job for the site is already waiting or running.
- Rate limit: 60 a minute per admin (the same as the owner's buttons).
- Audit: the admin's own entry `admin_site_start` / `admin_site_stop` /
  `admin_site_restart` (their IP, the account's username and the site's name). The
  owner's site gets `site_start` / `site_stop` / `site_restart` with source `admin`, so
  they see it in their activity but never who or from where.
- There are **no** admin routes for another user's files, data, logs, env vars,
  settings, deployments, edit, rebuild or delete.

### Archived sites

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /admin/archived` | admin | `page`, `done` (notice) | Page (50 per page, newest first): name, former owner, type, archived date, a transfer field per row. Nothing else about the sites |
| `POST /admin/archived/{siteId}/transfer` | admin + reauth | `targetUsername` | `303` → `/admin/archived?done=transferred`: the site belongs to that account, gets a free port, status `stopped`, never deployed (the former owner's deployments, build logs, jobs, usage samples and container log are deleted); files and data folder go with it. `422` empty or unknown username · `409` the account is disabled, blocked or at its limit (admins have no limit), already has a site of that name, no free port, or the site's `remove` job hasn't run yet · `404` unknown or not archived |

The new owner's site activity gets `site_receive` with source `admin`. Start (or
Restart) on a site that was never built queues its build first (§3).

### Settings

| Route | Access | Input | Returns |
|---|---|---|---|
| `GET /admin/settings` | admin | `done` (notice) | Page: port range ("not set" until saved), used / free counts, sites outside the range, last change (time, admin), deny-listed ports, limits per site, whether the port proxy is running |
| `POST /admin/settings/port-range` | admin + reauth | `start`, `end` (1024–65535, `start ≤ end`, no deny-listed ports) | `303` → `?done=range`; `422` field errors; `409` page listing the sites outside the new range (name, port, owner username) with a *Reassign* button — nothing saved |
| `POST /admin/settings/port-range/reassign` | admin + reauth | `start`, `end` | Saves the range and moves the sites outside it to the lowest free ports inside it, in one transaction; running sites get a `start` job, which moves their port without a restart → `200` page listing the moves once. `409` if the new range has too few free ports (nothing changed), `422` field errors |
| `POST /admin/settings/limits` | admin + reauth | `defaultCpus` (0.1–16), `defaultMemoryMiB` (64–65536), `defaultPids` (32–4096), `dataWarnMiB` (0–1048576, 0 = never) | `303` → `?done=limits`; `422` field errors. Replaces the `.env` limits; each site gets them at its next start, restart or deploy |
| `POST /admin/settings/smtp` *(Phase 5)* | admin + reauth | `host`, `port`, `username`, `password` (encrypted), `from`, `tls` | `200` saved; password never shown again |
| `POST /admin/settings/smtp/test` *(Phase 5)* | admin | `to` | `200` "Test e-mail sent" or error |

---

## 7. HTMX polling & SSE summary

| Route | Type | Interval |
|---|---|---|
| `GET /sites/rows` | poll | 5 s |
| `GET /sites/{siteId}/status` | poll | 5 s |
| `GET /sites/{siteId}/metrics` | poll | 15 s |
| `GET /admin/accounts/{userId}/sites/rows` | poll | 5 s |
| `GET /sites/{siteId}/logs/stream` | SSE | live |
| `GET /sites/{siteId}/deployments/{deploymentId}/logs/stream` | SSE | live |

Polling pauses while the browser tab is hidden. `app.js` cancels polled requests
(`hx-trigger="every …"`) in `htmx:beforeRequest`, because HTMX's filter expressions
(`every 5s [condition]`) need `eval`, which the CSP forbids. It also keeps the live log
to its newest 2 000 lines and scrolled to the bottom while the reader is there.

---

## 8. Webhook listener (separate port)

### `POST /hooks/{siteId}` — `signed` · rate-limited per IP and per site

Works with GitHub, Gitea and Forgejo (same headers). On only when
`AUTOHOSTER_WEBHOOK_LISTEN_ADDR` is set.

| Header | Rules |
|---|---|
| `X-Hub-Signature-256` | `sha256=<hex>` HMAC of the raw body with the site's webhook secret; compared in constant time |
| `X-GitHub-Event` | `push` handled, `ping` answered, others ignored |
| `Content-Type` | `application/json` |

Body: the Git host's push payload, ≤ 1 MiB. Only `ref` and `after` (commit SHA) are used.

| Response | When |
|---|---|
| `202` `{"queued": true}` | Push to the site's branch, auto-deploy on → deploy job queued (or one is already waiting, which will fetch this commit) |
| `200` `{"pong": true}` | `ping` event |
| `204` | Valid, but ignored (other branch, tag or deleted branch, auto-deploy off, site stopped, commit already deployed, other event) |
| `400` | Signed, but not a push payload |
| `401` | Bad or missing signature, **or** unknown site / site without repo or without a secret (same answer, so site IDs can't be probed) |
| `413` | Body over 1 MiB |
| `415` | Signed push that isn't `application/json` |
| `503` | Database not reachable: the git host shows the delivery as failed, and the poller catches up |
| `429` | Rate limited |

No session, no cookies, no CSRF (the signature replaces them). Nothing else is served on
this port: every other path → `404`.
