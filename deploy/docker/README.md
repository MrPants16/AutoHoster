# Docker setup (one time, on the AutoHoster server)

The executor builds and runs the sites with Docker. It never gets the Docker
socket itself (that would be root on the machine): it talks to
**docker-socket-proxy**, which only lets through the API areas it needs.

## 1. Install Docker Engine

Ubuntu: follow Docker's guide for Ubuntu (Docker 25 or newer; AutoHoster uses
Engine API v1.44). Check:

```sh
docker version --format '{{.Server.Version}} (API {{.Server.APIVersion}})'
```

Recommended in `/etc/docker/daemon.json` (then `sudo systemctl restart docker`):

```json
{
  "userns-remap": "default",
  "no-new-privileges": true,
  "live-restore": true,
  "log-driver": "json-file",
  "log-opts": { "max-size": "10m", "max-file": "3" }
}
```

`userns-remap` makes root inside a container an unprivileged user on the
host (ROADMAP Step 15). Set it **before** the first site is deployed: switching
it later hides existing images and containers.

## 2. Start docker-socket-proxy

```sh
docker compose -f deploy/docker/compose.yaml up -d
curl -s http://127.0.0.1:2375/v1.44/_ping   # prints OK
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:2375/v1.44/volumes   # 403
```

It listens on `127.0.0.1:2375` only, which is AutoHoster's default
`AUTOHOSTER_DOCKER_HOST`. Port 2375 is on the port deny-list, so no site can
get it.

**Two layers:** the proxy allows whole areas (`containers`, `images`,
`networks`, `build`). Inside those, AutoHoster's own client
(`backend/internal/dockerapi`) has an exact allow-list and refuses everything
else before it is sent: no `exec`, `attach`, `archive` (file copy), `update`,
`commit`, pulls or pushes, and never a privileged container.

## 3. Pull the base images (optional, makes the first builds faster)

The pinned images are listed in `backend/internal/sitetypes/images.go`. Pull
the ones your sites use, for example:

```sh
docker pull nginxinc/nginx-unprivileged:stable-alpine@sha256:f5116ed4606f3eb015dd4a8e28cb9b351476dc0ad4bc6e9f93b19cec130cdf03
```

## 4. Run the executor

```sh
sudo -u autohoster autohoster --env-file /etc/autohoster/.env executor
```

It logs `connected to Docker` and then waits for jobs. systemd units come in
ROADMAP Step 15. The `autohoster` user does **not** need to be in the
`docker` group (that group is root-equivalent); it only needs to reach
`127.0.0.1:2375`.

## What the executor creates

| Object | Name | Notes |
|---|---|---|
| Image | `site-<id>:<commit>` or `site-<id>:local-<time>` | newest 3 kept per site |
| Container | `site-<id>` | `cap-drop ALL`, `no-new-privileges`, CPU/memory/PID limits from `.env`, read-only root (except Custom Dockerfile), runs as uid 10001 (nginx: 101) |
| Network | `site-<id>-net` | one per site, no traffic between containers |
| Bind mount | `AUTOHOSTER_DATA_ROOT/<id>` → `/data` | the site's persistent data |

Everything carries the label `autohoster.managed=true`, so it can be listed with
`docker ps -a --filter label=autohoster.managed`.
