# Server setup, hardening, backups and restore

This guide is the whole path from a fresh Ubuntu server to a locked-down,
backed-up AutoHoster (ROADMAP Step 15, PLANNING.md §3.2, §9.1, §9.10). It
links to the detailed one-time guides where they already exist:

| Step | Guide |
|---|---|
| 1. User, NAS share, data folder | [storage/README.md](storage/README.md) |
| 2. MySQL database and accounts | [mysql/README.md](mysql/README.md) |
| 3. Docker (with `userns-remap`) and the socket proxy | [docker/README.md](docker/README.md) |
| 4. Binary and settings | below |
| 5. Firewall | below |
| 6. Dashboard TLS | below |
| 7. systemd units | below |
| 8. Backups | below |
| 9. Restore (and the test restore) | below |

The paths below are the defaults (`/usr/local/bin/autohoster`,
`/etc/autohoster/.env`, `/mnt/nas/hosted`, `/var/lib/autohoster/data`,
`/mnt/nas/backup`). Use your own where they differ.

## 4. Binary and settings

```sh
make build                                    # on your machine or the server
sudo install -m 0755 bin/autohoster /usr/local/bin/autohoster
sudo install -d -m 0750 -o root -g autohoster /etc/autohoster
sudo install -m 0640 -o root -g autohoster .env /etc/autohoster/.env
```

The settings file holds passwords and the master key: only root can change it,
only the `autohoster` group can read it. Every setting is explained in
[`.env.example`](../.env.example).

## 5. Firewall

Docker on its own lets every container reach the host and the whole LAN.
[`firewall/autohoster.nft`](firewall/autohoster.nft) closes that:

- **Site and build containers** (every bridge named `ahs-*`) reach the internet
  and nothing on your side: not this server (dashboard, MySQL, socket proxy,
  SSH), not your LAN or NAS, not each other. Only DNS to your resolvers gets
  through.
- **Site ports** take new connections only from your reverse proxy.
- **The dashboard port** answers only your LAN/VPN; **MySQL and the Docker
  API** only this machine.

It is its own nftables table (`inet autohoster`) and only ever drops, so it
works next to Docker's rules, ufw or your own, with Docker's iptables or
nftables backend, and it can't lock you out of SSH. (The ROADMAP named
Docker's `DOCKER-USER` chain; a separate table does the same job, survives
Docker restarts and also covers Docker's newer nftables backend, which has no
`DOCKER-USER`.)

1. Edit the block at the top of the file: your LAN/VPN ranges, the reverse
   proxy's address, your DNS servers (`resolvectl status` shows them), the
   dashboard port, and `SITE_PORTS`: the same range as on *Settings*. Change
   both together.
2. Open site ports on the LAN address only, in `.env`:
   `AUTOHOSTER_SITE_BIND_ADDR=192.168.1.20` (this server's LAN address).
3. Install and load it with the unit that loads it at every boot, before
   Docker starts:

   ```sh
   sudo install -m 0644 deploy/firewall/autohoster.nft /etc/autohoster/autohoster.nft
   sudo nft -c -f /etc/autohoster/autohoster.nft      # syntax check, changes nothing
   sudo install -m 0644 deploy/systemd/autohoster-firewall.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now autohoster-firewall
   ```

   After editing the file: `sudo nft -c -f …` again, then
   `sudo systemctl reload autohoster-firewall`. Docker *requires* this unit:
   if the file is broken, Docker doesn't start, rather than running sites
   without the firewall. `sudo nft delete table inet autohoster` removes it.

4. **Verify it from inside a container** (the ROADMAP's "done when"). Give it
   targets that answer this server, so a "blocked" means something:

   ```sh
   sudo deploy/firewall/verify.sh \
       --block 192.168.1.20:8080 \
       --block 192.168.1.30:445 --block 192.168.1.30:2049 \
       --allow deb.debian.org:80
   ```

   It always also tries this server through the container's gateway (SSH,
   dashboard, MySQL, Docker API) and one site container against another. Every
   line must say PASS or SKIP, and it ends with `0 failed`. Then check the
   other direction from another LAN machine: the dashboard opens, a site port
   (e.g. `curl http://192.168.1.20:8100/`) does not, except from the proxy.

Don't reload `nftables.service` while Docker runs if `/etc/nftables.conf`
starts with `flush ruleset` (Ubuntu's does): that deletes Docker's rules too
(`sudo systemctl restart docker` puts them back).

## 6. Dashboard TLS

The dashboard's cookies only work over HTTPS (`AUTOHOSTER_BASE_URL` must be
`https://` unless it is `localhost`). Pick one:

**A. The dashboard serves HTTPS itself.** Put a certificate for its name (from
your own CA, or Let's Encrypt with a DNS challenge) where the `autohoster`
user can read it:

```sh
sudo install -m 0640 -o root -g autohoster fullchain.pem /etc/autohoster/tls-cert.pem
sudo install -m 0640 -o root -g autohoster privkey.pem   /etc/autohoster/tls-key.pem
```

```ini
AUTOHOSTER_BASE_URL=https://autohoster.lan
AUTOHOSTER_LISTEN_ADDR=192.168.1.20:8443
AUTOHOSTER_TLS_CERT_FILE=/etc/autohoster/tls-cert.pem
AUTOHOSTER_TLS_KEY_FILE=/etc/autohoster/tls-key.pem
```

TLS 1.2 or newer only. A renewed certificate is picked up within 30 seconds,
without a restart; a half-written renewal is ignored and the old one kept. The
log warns two weeks before it expires. Put the port in `DASHBOARD_PORTS` of
the firewall file.

**B. Behind your reverse proxy.** The proxy does HTTPS and forwards to the
dashboard over your LAN:

```ini
AUTOHOSTER_BASE_URL=https://autohoster.example.com
AUTOHOSTER_LISTEN_ADDR=192.168.1.20:8080
AUTOHOSTER_TRUSTED_PROXIES=192.168.1.10
```

`AUTOHOSTER_TRUSTED_PROXIES` lets the dashboard take the client's address from
`X-Forwarded-For` (rate limits and the audit log need it); only list the
proxy. Put the proxy's address in `DASHBOARD_CLIENTS_V4` too. `serve` warns
at start if it serves plain HTTP on a network address with neither TLS files
nor trusted proxies set.

### Webhooks and private repositories (optional)

**Webhooks.** Sites look for new commits by themselves every few minutes. To
deploy a push at once, turn on the webhook listener and forward a public name
to it from your reverse proxy:

```ini
AUTOHOSTER_WEBHOOK_LISTEN_ADDR=192.168.1.20:8081
AUTOHOSTER_WEBHOOK_BASE_URL=https://hooks.example.com
```

It serves only `POST /hooks/{site}` and never the dashboard. Forward nothing
but that path, keep the request body unchanged (the signature covers it), and
keep the proxy in `AUTOHOSTER_TRUSTED_PROXIES`, so the rate limit counts the
git host's addresses. The firewall lets only your reverse proxy and LAN reach
the port (`WEBHOOK_PORTS`).

**Private repositories** need the SSH client: `sudo apt install openssh-client`.
GitHub, GitLab and Bitbucket work right away. For another git server, get its
host key, compare it with what the server's admin gives you, and point
`AUTOHOSTER_GIT_KNOWN_HOSTS_FILE` at it:

```sh
ssh-keyscan git.example.com | sudo tee /etc/autohoster/known_hosts
ssh-keygen -lf /etc/autohoster/known_hosts      # the fingerprints to compare
```

## 7. systemd units

| Unit | What |
|---|---|
| [`autohoster-firewall.service`](systemd/autohoster-firewall.service) | loads the firewall before Docker (step 5) |
| [`autohoster-executor.service`](systemd/autohoster-executor.service) | git, builds, containers; the only process with Docker access |
| [`autohoster-proxy.service`](systemd/autohoster-proxy.service) | the sites' ports: sends each one to the site's container; no Docker access |
| [`autohoster-serve.service`](systemd/autohoster-serve.service) | the dashboard |
| [`autohoster-backup.service`](systemd/autohoster-backup.service) + [`.timer`](systemd/autohoster-backup.timer) | the nightly backup (step 8) |

All run as `autohoster`, start only when the folders they use are mounted, and are locked down (read-only system, no privileges, no devices,
system call filter). Only the folders each one writes are writable.

```sh
sudo install -m 0644 deploy/systemd/autohoster-*.service deploy/systemd/autohoster-*.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now autohoster-proxy autohoster-executor autohoster-serve
systemctl status autohoster-proxy autohoster-executor autohoster-serve
journalctl -u autohoster-serve -f
```

Different paths? Never edit the installed files; override them:

```sh
sudo systemctl edit autohoster-executor
```

```ini
[Unit]
RequiresMountsFor=
RequiresMountsFor=/srv/nas/sites /srv/autohoster-data
[Service]
ReadWritePaths=
ReadWritePaths=/srv/nas/sites /srv/autohoster-data
```

`systemd-analyze security autohoster-serve` lists what the hardening covers.
Run `autohoster migrate` by hand after each update, before restarting the
units (they refuse to start on an old schema).

Without `autohoster-proxy` no site is reachable, and deploys wait for it
(*Settings* shows whether it runs). Restarting it closes every site's port for
about a second; the other two can restart at any time.

**Updating to the port proxy** (from a version before it):

1. Install the new binary and run `autohoster migrate`.
2. Put your values into the new `firewall/autohoster.nft` (new: `SITE_PORTS`
   and `WEBHOOK_PORTS`), then install and reload it (§5).
3. Install the units again, `daemon-reload`, `enable --now autohoster-proxy`,
   then restart `autohoster-executor` and `autohoster-serve`.
4. Sites keep running as they are. Each one moves behind the proxy at its next
   deploy or restart, with one last short gap.

Behind the proxy a site sees the visitor's address in `X-Forwarded-For` only,
no longer as the connection's own address.

## 8. Backups

`autohoster backup` writes one folder per run to `AUTOHOSTER_BACKUP_DIR`:

```
autohoster-20261231T024712Z/
  database.sql.gz.age   every table: accounts, sites, settings, history
  data.tar.gz.age       every site's persistent data folder, with owners and modes
  manifest.json         time, schema version, sizes, SHA-256 checksums
```

Both files are compressed and encrypted with [age](https://age-encryption.org)
to a public key. The server only has the public key: nothing on it, or on the
NAS, can read a backup. With a post-quantum key (`age1pq1…`) that stays true
even against a future quantum computer, which matters for backups kept for
years. The manifest is **signed** with a key derived from
`AUTOHOSTER_MASTER_KEY`: the public key isn't secret, so anyone who can write to
the NAS could make a "backup" of their own (say, with an extra admin account);
`restore` and `backup check` refuse any backup this master key didn't sign. The dump is consistent (one snapshot, no half
transactions) while the dashboard keeps running. A folder only gets its final
name once it is complete; older ones beyond `AUTOHOSTER_BACKUP_KEEP` are
removed after each run (your NAS snapshots can keep them longer).

**Not in the backup, on purpose:**

- *The site folders on the NAS* (git checkouts, uploads): the NAS snapshots them.
- *`AUTOHOSTER_MASTER_KEY`*: it decrypts the 2FA secrets in the database, so it
  must never sit next to the backups. Without it a restore brings back every
  account, but nobody can pass 2FA (admins would need reset links for everyone).
- *Images and containers*: they are rebuilt from the sites (step 9).

**Set it up:**

1. On **your own computer**, not the server, make the key pair with
   [age](https://github.com/FiloSottile/age) **1.4 or newer** (its releases page
   has binaries; distribution packages are often older, e.g. Ubuntu 24.04 has
   1.1.1, whose keys aren't post-quantum):

   ```sh
   age-keygen -o autohoster-backup-key.txt     # prints "Public key: age1pq1…"
   age-keygen -y autohoster-backup-key.txt     # prints the public key again
   ```

   A classic `age1…` key from an older age works too, but every backup then
   logs a warning.

   Keep `autohoster-backup-key.txt` offline, in two places (password manager and
   a USB stick or paper), **together with a copy of `/etc/autohoster/.env`**
   (it has the master key and passwords). That is everything a restore needs.

2. A second NAS share for backups (not inside the sites share), mounted at
   `/mnt/nas/backup` and writable by `autohoster`:

   ```sh
   sudo -u autohoster test -w /mnt/nas/backup && echo writable
   ```

3. In `/etc/autohoster/.env`:

   ```ini
   AUTOHOSTER_BACKUP_DIR=/mnt/nas/backup
   AUTOHOSTER_BACKUP_AGE_RECIPIENT=age1…        # the public key
   AUTOHOSTER_BACKUP_KEEP=14
   ```

4. Run one now, then turn on the nightly timer:

   ```sh
   sudo systemctl start autohoster-backup && journalctl -u autohoster-backup -n 20
   sudo systemctl enable --now autohoster-backup.timer
   systemctl list-timers autohoster-backup
   ```

   The backup unit reads the site data with `CAP_DAC_READ_SEARCH` (files there
   belong to the containers' remapped users) and can write only the backup
   folder.

5. Check a backup can be read, from any machine with the key and your saved
   `.env` (it changes nothing; of the settings it only needs the master key):

   ```sh
   autohoster --env-file saved.env backup check --identity autohoster-backup-key.txt /mnt/nas/backup/autohoster-20261231T024712Z
   # backup OK: created …, schema version 7, 412 SQL statements, 3 sites, …
   ```

## 9. Restore

Use this after losing the server, and **once now on a spare machine or VM** to
know it works (the ROADMAP's "done when": accounts, sites and data come back).
A restore only ever goes into an **empty** database and an **empty** data
folder; it refuses anything else.

1. **A machine like the server:** Ubuntu, Docker with the same
   [`daemon.json`](docker/daemon.json) (`userns-remap`!), MySQL 8.4, the
   `autohoster` user, the binary, the NAS sites share mounted (a test VM may
   use a copy, or an empty folder with the `.autohoster-root` marker; sites
   then have no files to build from). Steps 1–4 above.
2. **Settings:** copy the saved `.env` to `/etc/autohoster/.env`, with the
   **same `AUTOHOSTER_MASTER_KEY`**. Change addresses (listen address, base URL)
   if the machine differs; a test VM should not use the real domain.
3. **An empty database and its accounts:**

   ```sh
   sudo autohoster --env-file /etc/autohoster/.env accounts-sql | sudo mysql
   ```

   Don't run `migrate` first: the restore brings back the tables.
4. **An empty data folder:**

   ```sh
   sudo install -d -m 0700 -o autohoster -g autohoster /var/lib/autohoster/data
   ```

5. **The key, only for the restore:**

   ```sh
   sudo install -m 0600 autohoster-backup-key.txt /root/autohoster-backup-key.txt
   ```

6. **Check, then restore** (as root, so files get their owners back):

   ```sh
   B=/mnt/nas/backup/autohoster-20261231T024712Z     # the newest backup
   sudo autohoster --env-file /etc/autohoster/.env backup check --identity /root/autohoster-backup-key.txt "$B"
   sudo autohoster --env-file /etc/autohoster/.env restore --identity /root/autohoster-backup-key.txt "$B"
   ```

   It checks the manifest's signature (so the `.env` must have the **same
   master key**) and the checksums, decrypts, loads the database with the migrate
   account, writes the data folders, then applies newer migrations and the
   runtime account's grants (a backup from an older version is brought up to
   date; one from a newer version is refused). It ends with
   `restore complete`. If it stops halfway, empty both and run it again:
   `sudo mysql -e 'DROP DATABASE autohoster'` (your `AUTOHOSTER_DB_NAME`), step 3
   again, and empty the data folder.

7. **Remove the key:** `sudo shred -u /root/autohoster-backup-key.txt`
8. **Start:** firewall, executor, serve (step 7).
9. **Bring the sites back:** images and containers aren't in backups. Log in
   as an admin and press **Deploy** (git sites) or **Rebuild** (uploaded
   sites) once on every site; until then a site's Start says its image isn't
   on this server.
10. **Check** (and write down the date of the test in the table below):
    - log in with your password and 2FA; the accounts list shows every user;
    - every site is listed with its name, port and folder;
    - a site with persistent data still has it (e.g. its SQLite database);
    - `sudo deploy/firewall/verify.sh …` passes on the new machine.

| Test restore | Date | Backup used | Result |
|---|---|---|---|
| spare machine/VM | _not yet_ | | |
