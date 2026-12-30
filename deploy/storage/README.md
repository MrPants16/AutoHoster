# Site storage — one-time server setup

AutoHoster keeps two kinds of site files (PLANNING.md §3, §3.1):

| What | Where | Setting |
|---|---|---|
| Site folders (git checkouts, uploaded files) | the NAS share, mounted as a folder on the Ubuntu server, e.g. `/mnt/nas/hosted` | `AUTOHOSTER_SITES_ROOT` |
| Persistent data of each site (`/data` in its container) | this server's own disk, e.g. `/var/lib/autohoster/data` | `AUTOHOSTER_DATA_ROOT` |

The two must not be inside each other (the config check refuses that). These steps are
done once, by hand, as root. The paths below are the defaults from `.env.example`;
use your own if they differ.

## 1. A system user for AutoHoster

```sh
sudo useradd --system --home-dir /var/lib/autohoster --shell /usr/sbin/nologin autohoster
```

`autohoster serve` (uploads) and `autohoster executor` (git, builds) both run as this
user, so it must be able to write to the sites folder.

## 2. The sites folder on the NAS

1. Mount the share (any NAS works; NFSv4 keeps file modes and symlinks that git needs,
   SMB doesn't). Example `/etc/fstab` line:

   ```
   nas.lan:/hosted  /mnt/nas/hosted  nfs4  rw,hard,noexec,nosuid,nodev,_netdev  0  0
   ```

2. **Only after the share is mounted**, put the marker file into it:

   ```sh
   mountpoint /mnt/nas/hosted          # must say "is a mountpoint"
   sudo touch /mnt/nas/hosted/.autohoster-root
   ```

   The marker lives on the NAS, not on this server's disk. If the share isn't mounted,
   `/mnt/nas/hosted` is the empty local folder without the marker, and AutoHoster
   refuses to create, change or build any site there instead of quietly writing to the
   local disk. Check it once: unmount the share, `ls -a /mnt/nas/hosted` must not show
   `.autohoster-root`, then mount it again.

3. Give the `autohoster` user write access to the sites folder. With NFS and
   `root_squash` this is done on the NAS: make the export's folder owned by the UID/GID
   that `autohoster` has on this server (`id autohoster`), mode `0755`.

   ```sh
   sudo -u autohoster test -w /mnt/nas/hosted && echo writable
   ```

## 3. The persistent data folder on this server

```sh
sudo install -d -m 0700 -o autohoster -g autohoster /var/lib/autohoster/data
```

AutoHoster creates one folder per site in it (`/var/lib/autohoster/data/<siteId>/`,
mounted into the site's container at `/data`). The site folders are mode `0777`,
because the container runs as its own user (uid 10001), never as `autohoster`.
That is only safe because the data folder itself is `0700`: the executor refuses to
start if it is reachable by other users. It must be on the local disk: databases and SQLite files on a network
share risk corruption. Nobody browses these folders in the dashboard; AutoHoster only
measures their size.

## 4. systemd: don't start without the share

The AutoHoster units in [`deploy/systemd/`](../systemd/) start only once the share is
mounted (`RequiresMountsFor=/mnt/nas/hosted /var/lib/autohoster/data`). If your
paths differ, change them with an override, as [`deploy/README.md`](../README.md)
shows:

```sh
sudo systemctl edit autohoster-executor
```

## 5. Check

```sh
curl http://127.0.0.1:8080/healthz      # "ok"; "nas" means the marker is missing
```

Use the port from `AUTOHOSTER_LISTEN_ADDR`. `/healthz` and every job run the same check.
