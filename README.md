<div align="center">

# Pipewright

**A lightweight, self-hosted DevOps & infrastructure platform.**
A single static Go binary (frontend embedded, zero runtime dependencies) —
CI/CD, multi-server deploy, and container ops, plus a built-in registry,
gateway + certificates, an app store, and Redis / object-store / PVE / Ceph
management, all in one binary.

[![Release](https://img.shields.io/github/v/release/MyLinkPi/pipewright)](https://github.com/MyLinkPi/pipewright/releases)
[![CI](https://github.com/MyLinkPi/pipewright/actions/workflows/ci.yml/badge.svg)](https://github.com/MyLinkPi/pipewright/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

English | [简体中文](README.zh-CN.md)

</div>

> [!IMPORTANT]
> This project is a heavily customized fork of [Pipewright](https://github.com/MyLinkPi/pipewright),
> substantially extended and reworked on top of the original. **It is incompatible with upstream**:
> data, configuration, and pipelines cannot be swapped or upgraded between the two. Do not mix
> binaries and data directories across versions, and do not report issues or send PRs for this
> fork upstream. Evaluate this fork's own maintenance status before adopting it.

---

## Why Pipewright

Pipewright packs "continuous integration, multi-server deployment, and server/container ops" into **one static binary**: download, start, open the browser — that's the entire install. No multi-tool assembly, no plugin maze.

It has since grown well past CI/CD: a built-in registry, HTTPS domain gateway with managed certificates, one-click app-store deploys, platform backup & restore, and database / Redis / object-store / PVE / Ceph management — aiming to be the control plane of your self-hosted infrastructure.

Out of the box:

- Single-binary deploy, zero runtime dependencies, one-click self-update from the UI
- Visual pipeline orchestration (DAG canvas) with pipeline-as-code evolving per branch
- Isolated builds in containers, agentless multi-server deploy, zero-downtime cutover + rollback
- Auto HTTPS + domain reverse proxy, built-in registry (artifact push + base-image cache)
- One-stop management of servers, containers, databases, Redis, object stores, PVE, and Ceph
- One-click parameterized deploys from app-store templates
- DORA metrics out of the box, optional AI failure diagnosis (fully degradable)

## Screenshots

**Global overview** — projects, run success rate, server health, and DORA metrics, all on one screen:

![Dashboard](docs/screenshots/dashboard.png)

**Visual pipeline orchestration** — a two-level (stage/job) DAG canvas: horizontal links for serial, vertical side-by-side for true parallel. Supports matrix builds, manual approval gates, sidecar services, and post-stage steps; the canvas and YAML round-trip both ways:

![Pipeline canvas](docs/screenshots/pipeline-canvas.png)

**Run detail** — stage transitions, live logs (SSE push + history replay), build artifacts and image references, and per-step status:

![Run detail](docs/screenshots/run-detail.png)

**Container management** — one-stop management of containers/images/Stacks/volumes/networks across hosts, with lifecycle operations, live stats, logs, and an interactive terminal:

![Container management](docs/screenshots/containers.png)

## Feature Overview

- **🔐 Security foundation** — single-admin auth (argon2id + CSRF) · encrypted credential vault (NaCl secretbox, masked display, never plaintext) · OAuth app onboarding for Gitee / GitHub / GitLab / self-hosted instances (the access token lands straight in the vault as a reusable credential) · append-only audit (SQLite triggers hard-block UPDATE/DELETE) with an optional remote sink · per-run secret redaction across logs, diagnostics, and notifications.
- **🧩 Projects & pipelines** — visual orchestration canvas (stage DAG + intra-stage job-level DAG) · matrix builds · manual approval gates (approve straight from a notification via signed link) · sidecar services (attach DB/Redis for tests) · stage `when` conditions + post-stage steps · typed run parameters (enum/bool/number, validated at trigger time) · triggers: webhook (Gitee / GitHub / Gitea / Gogs; event toggles + branch-filter glob allowlist + path filters; in a multi-environment cluster, any environment that receives a delivery auto-forwards it to the owning environment, and the receive endpoint can be copied against another environment's address), 5-field cron, and upstream→downstream pipeline chaining (loop-safe by depth + path guards) · per-project concurrency caps with FIFO queueing · a reuse library of pipeline templates, variable groups, and custom nodes · server-authoritative validation.
- **📝 Pipeline as code** — commit the pipeline structure to `.pipewright.yml` and let it evolve per branch, with the canvas as the always-available fallback ([details below](#pipeline-as-code-gitops)).
- **🏗 Isolated builds & artifacts** — version-pinned isolated builds inside containers (docker/nerdctl/podman) · a local bare-mirror repo cache (incremental fetch, then a workspace in seconds) · build dependency caching keyed by branch + lockfile hash · a content-addressed artifact store that keeps the **real bytes** of jar/dist for deployment (not just a placeholder reference) · image build + push to private registries with image GC · a **built-in registry**: a self-managed registry:2 dual-service stack on the control node (artifact push + pull-through base-image cache) with one-click daemon.json rollout (when disabled, an upstream registry proxy can be configured and rolled out as every machine's registry mirror); optionally mount a publicly trusted certificate from Certificate Management to serve **HTTPS** (zero client config; plain-HTTP mode falls back to insecure-registries) · a one-click **image upgrade** in Settings pulls the latest registry:2 and rebuilds the containers only when the image actually changed (artifact and cache volumes untouched) · a multi-node build machine pool: label a server to make it a build machine, then schedule by label selector at project or stage level (priority, pipeline affinity, then load; queues when all busy, default 1 concurrent build per machine; builds are offloaded over SSH and tokens stay on the control node — a control node without any container CLI still works, running builds purely on the remote pool) · JUnit + Cobertura test reports feeding quality gates that fail the stage and block downstream deploys · live terminal logs (SSE) + history replay · read-only code browsing (Monaco) · an **artifacts admin page**: inspect/download/delete artifacts across all runs in one place (files stream from the artifact store; images export as tar via server-side pull + save; deletion also cleans builtin-registry tags and unreferenced blobs, fully audited).
- **🚀 Multi-server deployment** — agentless deploy over SSH · health gating · zero-downtime cutover + failure rollback · parallel fan-out across hosts + visible partial failures · command-style deploys (restart a service with no artifact).
- **🕸 Cluster (peer federation over EasyTier)** — every deployed Pipewright is an equal **node**; nodes form a mesh over [EasyTier](https://github.com/EasyTier/EasyTier) (WireGuard-encrypted, hole-punching with relay fallback — managed as a supervised subprocess, or point at your own instance). Inter-node traffic rides the EasyTier virtual network and is signed with per-node ed25519 keys; **permissions deny by default** — each node independently decides which peers may *see* its servers/projects/runs, *push* artifacts/images, and *trigger* its workflows. Two new pipeline nodes: **push to cluster node** (streams this run's artifacts — images travel as `docker save` archives — to a peer; the first push auto-creates the 1:1 linked project there) and **trigger node workflow** (starts a peer's pipeline, optionally waiting and streaming its logs back into this node). Receiving nodes get a **"pushed source"** project type: revisions accumulate per push, and at manual run time you pick the revision plus which artifacts/images to deploy. The cluster page shows every peer with its EasyTier link (p2p direct, or relayed via which node), latency, machine metrics, and pipeline status — only what each peer grants you. Missing `easytier-core`/`easytier-cli` binaries **auto-download on first enable** from EasyTier's official GitHub releases (via the platform's release mirror setting, sha256-digest verified), or place them under `<data>/bin` / set `PIPEWRIGHT_EASYTIER_BIN` yourself — Settings → Cluster also has a manual download button.
- **🌐 Gateway reverse proxy (cluster-wide) + managed certificates** — one nginx gateway container on each host you pick, orchestrated over the same SSH + docker path as container ops (render nginx.conf → `nginx -t` → graceful reload): register a base domain, then `service + base domain` becomes an HTTPS subdomain (`abc.efg.com`). **Cluster model**: an instance is (server, host port) — every gateway host renders the same config and proxies `server-address:port` members for **all cluster instances**, including services not deployed locally; container instances are auto-registered at deploy time with **auto-allocated host ports** (range-probed, default 20000-30000 — open that range in the firewall), and the deploy node registers the service with base-domain + name via **one-click generate**, keeping instances and ports in sync (stale instances pruned automatically). Container upgrades roll with surge→warm-up→atomic swap→drain→scale-down (zero downtime); host services register with a port and roll via detach→upgrade→health→re-attach while the rest of the cluster keeps serving. Health checks need only the probe path — the port is derived automatically. The gateway image itself upgrades in one click: pull on every gateway host, compare image IDs, and rebuild the container only when it changed — config and certs stay in the named volume. Certificates are a first-class object: a self-hosted **acme.sh** (vendored into the binary and running **locally on the control node** as plain shell scripts — no image pipeline, no gateway dependency, only needs sh + curl + openssl on the control node) issues and auto-renews them over **DNS-01 with Cloudflare / DNSPod / Alibaba Cloud DNS** (wildcards included, Let's Encrypt / ZeroSSL / BuyPass, renewed 30 days before expiry by the platform scheduler), existing certs can be imported, PEM lives sealed in the vault, and issued certs deploy to matching base domains automatically — all visible on the certificate management page.
- **🔒 Platform HTTPS (host nginx)** — when the host Pipewright runs on already has nginx installed, Pipewright can publish **its own web UI over HTTPS**: pick the domain, pick a certificate from the certificate management page, and it deploys the cert + a `/etc/nginx/conf.d` vhost (443 ssl proxying the platform port, 80→443 redirect) locally on that host, validates with `nginx -t` (auto-rollback on failure), verifies the include actually loads via `nginx -T`, then hot-reloads — requires root or passwordless sudo, coexisting with the host's existing nginx config. Certificates redeploy automatically on renewal, and a cert in use by platform HTTPS cannot be deleted by accident.
- **📣 Notifications** — WeCom / DingTalk / Lark (Feishu) / Slack / email / custom webhook · fine-grained event→channel routing · templates + custom variables · rich Lark cards with approve/detail action buttons and a release summary · in-pipeline notification nodes.
- **🖥 Server & container ops** — multi-host status overview (CPU/memory/disk) plus time-series trend charts · container/image/Stacks/volume/network management · container create/inspect/prune · live + historical service logs · live stats · interactive container terminal · web ops terminal (host shell, full copy-paste/signal support) · configurable anomaly detection that runs on a timer, dedupes by cooldown, and routes alerts to your notification channels.
- **🔗 SSH tunnels** — local (-L) / remote (-R) / dynamic (-D, built-in SOCKS5) port forwarding · the SSH target is either a registered server (reusing its credentials and jump chain) or **any direct host not in the server list** (credentials come from the vault) · each tunnel runs in a detached helper child process: auto-reconnect on failure, and **tunnels survive platform restarts** — on host restart/upgrade the helper is orphaned but keeps forwarding, then is re-adopted with zero interruption by heartbeat after startup (same mechanism that supervises cluster EasyTier) · the tunnels page monitors live runtime state (status/pid/reconnects/actual port/last error) with one-click connectivity tests and helper log viewing · a VPN tunnel mode (-w, point-to-point tun) also exists but is **not recommended** — Linux control node only, requires PermitTunnel on the target sshd and usually root; prefer the built-in cluster mesh (EasyTier) instead.
  ⚠️ **Known issue**: under Docker deployment, a container restart terminates every process inside the container (including tunnel helpers), interrupting all forwarded traffic (tunnels are rebuilt automatically once the container is back, but there is an outage window) — **for always-on tunnels prefer binary / source deployment**, see "Install / Deploy".
- **📊 Machine monitoring (ssar)** — deep server metrics via [ssar](https://github.com/MyLinkPi/ssar) (self-maintained fork of Anolis ssar): installer packages (rpm/deb) auto-download from its GitHub releases (mirror-aware, sha256-verified) and deploy to Linux targets over SSH (root or passwordless sudo; the package installs the `sresar` collector as a systemd service that keeps 7 days of local history at 60s / 5s granularity). The platform samples each machine periodically into its own time-series (CPU breakdown, memory, 5s-level load, TCP retransmits) for overview charts, and a drill-down panel queries the machine-local fine-grained history on demand across whitelisted views (cpu/mem/tcp/retran/softirq/load5s/…). Existing status/anomaly pipelines stay untouched.
- **🛒 App store & middleware management** — one-click parameterized deploys from app-store templates (built-ins: MySQL / Redis / Postgres / Nginx / RustFS / RabbitMQ / Gitea / Redpanda, plus your own custom templates; allowlist-validated parameters, auto-generated secrets returned only once in the deploy response; deployed instances upgrade in place with one click — re-render the latest template + compose up -d, untouched params and secrets keep their current values, volumes preserved; a failed deploy can be retried with the same effective params — generated secrets are reused rather than regenerated, and already-downloaded image layers resume) · database management (register MySQL / PostgreSQL instances and browse data online; read-only by default, writes need an explicit audited unlock) · Redis management (instance registry + key browsing/edit/TTL via SCAN cursor pagination, per-type truncated value previews; app-store Redis deploys auto-register an instance) · object-store integration (Aliyun OSS / S3-compatible RustFS multi-account onboarding, bucket browsing (pick an instance, then any bucket) and bucket creation from the browser view (bucket only, no implicit config), and a pipeline `oss_upload` node for direct uploads).
- **🧊 PVE & Ceph management** — register a PVE host and the cluster is auto-discovered over SSH and pooled (API token sealed in the vault; physical hosts are barred as build/deploy targets, write ops read-only by default with an explicit audited unlock) · pure-API VM creation: template clone / .vma restore, cloud-image Cloud-Init, and LXC containers, batch 1–50 (incrementing static IPs, per-item fault tolerance) with optional auto-registration as deploy targets · Ceph clusters bootstrap via cephadm (background task with step/log polling) with host/OSD/pool/RBD/CephFS management (dashboard password lives only in the vault).
- **🤖 AI assist (optional, fully degradable)** — bring your own Claude / OpenAI / Ollama endpoint (API key encrypted in the vault). Automatic root-cause diagnosis when a build or deploy fails, with a 👍/👎 feedback loop and accuracy stats · repo analysis → generated pipeline draft · success-vs-failure commit diff · script risk annotation · natural-language→shell assistant and container diagnosis in the ops terminal. The core CI/CD path never depends on any of it (NFR-10).
- **📈 Metrics** — the four DORA metrics (deployment frequency / lead time for changes / change failure rate / mean time to restore) out of the box, with Elite/High/Medium/Low performance bands.
- **🧹 Housekeeping & platform** — configurable run-data retention sweeper (off by default; never touches in-flight runs) · SQLite (pure Go) or MySQL · 8 UI languages (zh-CN / zh-HK / en / ja / ko / de / fr / es) including server-side localization of API error messages.
- **💾 Platform backup & restore** — Settings → Backup packs the platform's own data into a single-file `.pwb` archive: SQLite via an online consistent `VACUUM INTO` snapshot (tables/triggers/data included), MySQL mode via a pure-Go SQL dump (no external binaries); optionally bundles the acme/ CA accounts and the artifact store; the vault master key can ride along sealed with an argon2id-derived passphrase (never in cleartext). Scheduled backups (interval + local retention), downloads, per-file sha256 verification, and automatic upload to object storage for off-site copies. The **database** and **Redis** pages offer per-instance backup & restore right on the existing instance views (no new pages): MySQL dumps over the wire protocol wherever it runs, managed-host PostgreSQL/Redis go full-fidelity via SSH + docker exec (pg_dumpall / RDB export), external PostgreSQL uses a protocol-subset dump (tables/constraints/indexes/sequences/data/views — no functions/triggers/extensions, noted in the UI), and external Redis is honestly marked unsupported; per-instance schedules, retention, optional compression (none/gzip/zstd), and auto-upload to object storage, with restores (local record / uploaded file / straight from object storage) always preceded by a pre-restore safety backup, and read-only instances must be unlocked first. Restores require an explicit, non-defaulted choice for admin credentials (use the archive's or keep the current instance's) plus a second confirmation. Two restore entrances share one core: the offline CLI `pipewright restore <archive.pwb>` (run with the service stopped; current data is moved to restore-safety/, the master key lands in a 0600 file with configuration hints) and **in-UI online restore** — from a local upload **or pulled straight from object storage** — (upload/pull → verify → stage → self-restart once runs go idle, reusing the self-update reexec machinery; the passphrase is sealed with the current master key into the pending-restore marker, never stored in cleartext).
- **🔄 Update check + one-click self-update** — Settings → System checks GitHub for the latest release with semantic comparison; binary deployments can **auto-update with one click** from the UI (download + checksum verification + atomic replace + self-restart), while Docker deployments get the exact upgrade command.

> Security is non-negotiable: credentials stored as ciphertext only, commands arrayified against injection, outbound SSRF locked down, logs redacted.

## Users & permissions

Two roles ship built in — a single admin account plus multiple normal users, strictly separated:

- **Admin** — the platform's one super account, generated on first launch (or set via `PIPEWRIGHT_ADMIN_PASSWORD`). Full access to everything: projects, pipelines, servers, containers, notifications, AI, settings, and so on.
- **Member (normal user)** — invited and registered by an admin. **Deny by default**: everything is hidden unless explicitly granted. A member can only:
  1. see **the projects they have been added to** (read-only list);
  2. **trigger runs** on those projects;
  3. **view run details and live/history logs** (including artifact downloads).

  The admin settings shell, user management, servers, containers, the app store, notifications, AI, and every other page/endpoint are invisible to members — requests return 403.

**Invite → register flow**: an admin opens *User management* and generates a one-time invitation link (valid 7 days by default) → sends the link over a secure channel → the invitee opens it and sets their own username and password (auto signed in) → the admin adds them to a project → the member can then see and run that project under *My projects*.

**Admin path**: left nav *User management* → create / copy / revoke invitations; pick a project → add or remove members. Members land on *My projects / Runs / My settings*.

> Details (role model, permission matrix, deny-by-default middleware, migrations, and security notes) live in [docs/user-management.md](docs/user-management.md).

## Install / Deploy

Pick any of four form factors. The platform itself is a single static binary with **zero runtime dependencies** (no Go/Node required).

> **Docker prerequisite**: the platform itself doesn't depend on Docker, but **"isolated builds / container deployment" do require Docker** (without it, it degrades to a stub runner and performs no real builds). The console / SSH deployment / notifications don't need Docker. The one-click script **detects Docker** and prompts if it's missing; on Linux you can set `INSTALL_DOCKER=1` to auto-install it (via the official get.docker.com); on macOS, install Docker Desktop.

### ① One-line install from a release (Linux / macOS, recommended)

When no local build artifact exists, `install.sh` automatically downloads the platform binary from the GitHub Release (sha256-verified) and installs it — no Go/Node needed, and no local compilation on low-memory machines:

```bash
curl -fsSL https://raw.githubusercontent.com/MyLinkPi/pipewright/master/install.sh | sh

# Install as a systemd service right away (auto-start + one-click self-update; Linux, requires root):
curl -fsSL https://raw.githubusercontent.com/MyLinkPi/pipewright/master/install.sh | SETUP_SERVICE=1 sh

# Download from your own fork's releases (push a v* tag and GitHub Actions builds them),
# or pin a version with PIPEWRIGHT_VERSION=v1.2.3:
curl -fsSL https://raw.githubusercontent.com/<owner>/pipewright/master/install.sh | \
  PIPEWRIGHT_RELEASE_REPO=<owner>/pipewright sh
```

On networks where raw.githubusercontent.com is unreachable (e.g. mainland China), route the one-liner through a prefix-style proxy and let the upgrade source use it too:

```bash
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/MyLinkPi/pipewright/master/install.sh | \
  SETUP_SERVICE=1 PIPEWRIGHT_RELEASE_REPO=MyLinkPi/pipewright \
  PIPEWRIGHT_RELEASE_MIRROR=https://gh-proxy.com/https://github.com sh
```

To upgrade, **re-run the same command**: it enters upgrade mode, replaces the binary and restarts the service. If GitHub is unreachable, point `PIPEWRIGHT_RELEASE_MIRROR` at a mirror (a GitHub-path-compatible reverse proxy, or a prefix-style proxy such as `https://gh-proxy.com/https://github.com`); `PIPEWRIGHT_NO_DOWNLOAD=1` restores the old "error out when no local artifact" behavior.

> Windows users: download `pipewright_<version>_windows_<arch>.zip` from [Releases](https://github.com/MyLinkPi/pipewright/releases), unpack and run `pipewright.exe` directly (no systemd, so install.sh doesn't apply).

### ② Install from a local build (Linux / macOS)

`install.sh` installs the binary produced by a **local `make build`** to `/usr/local/bin` (includes Docker detection; with no artifact in the repo root it falls back to the ① download mode). Go and Node are required first:

```bash
git clone https://github.com/MyLinkPi/pipewright && cd pipewright
make build
sh install.sh

# Binary elsewhere / custom install dir / auto-install Docker on Linux too:
BIN_PATH=/path/to/pipewright INSTALL_DIR=$HOME/.local/bin INSTALL_DOCKER=1 sh install.sh

# Run (without PIPEWRIGHT_ADMIN_PASSWORD, the first launch generates a random
# password into <data dir>/admin_password.txt)
PIPEWRIGHT_MASTER_KEY=$(openssl rand -base64 32) \
  pipewright          # open http://localhost:8080; password in admin_password.txt, change it after login
```

**Recommended: install as a systemd service** (auto-start on boot + restart on crash + one-click self-update available; Linux, requires root). The script persists the master key to `/etc/pipewright/master.key`, stores data in `/var/lib/pipewright`, and writes config to `/etc/pipewright/pipewright.env`:

```bash
SETUP_SERVICE=1 sh install.sh
# Status / logs: systemctl status pipewright  ·  journalctl -u pipewright -f
# Change port etc.: edit /etc/pipewright/pipewright.env then systemctl restart pipewright

# Use MySQL instead of the default SQLite (DSN is go-sql-driver format; parseTime=true is required):
SETUP_SERVICE=1 PIPEWRIGHT_DB_DRIVER=mysql \
  PIPEWRIGHT_DB_DSN='user:pw@tcp(host:3306)/pipewright?parseTime=true&charset=utf8mb4' \
  sh install.sh
```

> Windows users: run `make build` in Git Bash and execute `./pipewright.exe` directly, or download the zip from [Releases](https://github.com/MyLinkPi/pipewright/releases) (no systemd, so install.sh doesn't apply).

### ③ docker compose (recommended for self-hosting)

```bash
curl -fsSLO https://raw.githubusercontent.com/MyLinkPi/pipewright/master/docker-compose.yml
curl -fsSLO https://raw.githubusercontent.com/MyLinkPi/pipewright/master/.env.example
cp .env.example .env       # generate MASTER_KEY with: openssl rand -base64 32; admin password is optional (random on first launch)
docker compose up -d       # data persists in the named volume pipewright-data; see .env comments to switch to MySQL
```

> **Enabling the cluster (EasyTier) inside Docker**: the managed `easytier-core` must create a TUN device, so all three are required — mount `/dev/net/tun`, grant `NET_ADMIN`, and run as root (`user: "0:0"` in compose). The image defaults to distroless **nonroot** (UID 65532); the kernel clears permitted/effective capabilities for a non-root process on `execve`, so **`devices` + `cap_add` alone are not enough** — EasyTier keeps running and peer-advertised routes stay visible, but the node never gets a virtual IP (the cluster page shows a matching hint). For `docker run` use `--user 0:0 --device /dev/net/tun --cap-add NET_ADMIN`. If you don't want a root container, run EasyTier on the host (systemd) and attach the container over host networking in external mode.

### ④ docker run (fastest trial)

```bash
docker run -d -p 8080:8080 -v pipewright-data:/data \
  -e PIPEWRIGHT_MASTER_KEY=$(openssl rand -base64 32) \
  ghcr.io/mylinkpi/pipewright:latest
# initial admin password (random, 0600): docker exec <container> cat /data/admin_password.txt
```

> **⚠️ Note for SSH tunnel users (known issue)**: a Docker container restart terminates **all** processes inside the container — image swaps via `docker compose up -d`, host reboots, container crashes — killing the tunnel helper child processes and dropping every connection being forwarded through them (tunnels are rebuilt automatically once the container is back, but there is an outage window). **If you rely on always-on SSH tunnels (e.g. a local forward to a database port, or a remote reverse forward), prefer binary / source deployment** (forms ①② or "Build from source"): under systemd supervision the tunnel processes are independent of the platform process, so platform restarts and one-click self-upgrades never interrupt them.

### ⑤ Cluster client (`pwclient`: Windows tray + web UI; Linux/macOS foreground UI)

Join a Win11 machine into the cluster network (EasyTier mesh) with freely configurable
subnet routes — remote subnets are reachable through the node that advertises them, with
built-in userspace NAT so **no return routes are needed inside those subnets**.

1. **Server side** (admin UI → *Settings → Cluster*): add the CIDRs this node can reach
   under "Subnet proxy CIDRs" (e.g. `192.168.30.0/24`), then click **Export client config**
   to download `pipewright-client.yaml` (contains the plaintext network secret — keep it safe).
2. **Client side**: **Windows** — grab the installer `pwclient_<version>_windows_amd64_installer.exe`
   from the release and run it: it stops any running client, installs to `C:\Program Files\Pipewright
   Client`, registers the background service (auto-start, LocalSystem, auto-connects on boot without a
   login prompt), and launches the tray on finish. Prefer a portable copy? Grab `pwclient_windows_amd64.zip`
   (or `make build-client`), unzip, run `pwclient.exe` and click **Install service** (one UAC prompt).
   Either way the tray icon plus a WebView2 main window
   (falls back to an Edge `--app` window or the default browser when the WebView2 runtime is
   missing) shows the whole current configuration.
   **Linux/macOS** — build from source (`make build-client-all`) and run `./pwclient ui`: the core
   runs in the foreground and the same UI opens in your browser (no system service, tray or
   login autostart on those platforms).
3. **The configuration is visible and editable field-by-field**: the UI loads `GET /api/config`
   on start, so you can inspect the complete config and change a single field (peers, virtual IP,
   hostname, EasyTier RPC, routes, SOCKS5/exit nodes, Aliyun security groups, ...) and save only
   that card — only the changed keys are submitted. Importing the exported YAML is a shortcut,
   not the only path. Saves apply immediately (the mesh may reconnect briefly); secrets are
   write-only and never echoed back.
4. **Routes**: leave the route list empty to route **all** advertised subnets through the
   tunnel, or list specific CIDRs to pin exactly which subnets this machine routes.
5. **Mutual backup for one subnet**: multiple nodes may advertise the **same** CIDR — e.g.
   two environments that can both reach `192.168.30.0/24`. EasyTier picks a single gateway
   per CIDR on each node (shortest path) and switches to the remaining advertisers
   automatically when that gateway goes offline (measured in seconds on 2.6.4). Caveats:
   no operator-controlled priority/metric for subnet proxies yet (upstream
   [EasyTier#1933](https://github.com/EasyTier/EasyTier/issues/1933)), no load balancing
   (single winner per CIDR), and a node never routes its own advertised CIDR through a
   remote peer (upstream loop guard). The cluster page and `pwclient status` show the
   primary and backup gateways per CIDR.
6. **Local SOCKS5 proxy (optional)**: enable it in the client (default port 1080) and point
   any app's proxy at `socks5://127.0.0.1:1080` — that app then reaches the virtual network
   and advertised subnets through the tunnel without touching system routes. Note: no auth
   (local-machine only — the client adds a firewall rule blocking LAN access to the port),
   and domain names resolve via the local DNS, so prefer IPs for internal hosts.
7. **Upgrades**: the client has a **Check for updates / Upgrade to vX** action; the CLI
   equivalents are `pwclient upgrade --check` (read-only, no admin), `pwclient upgrade`
   (one UAC prompt: stops the service, swaps the exe, refreshes the bundled EasyTier `bin/`,
   restarts the service) and `--tag vX.Y.Z` / `--force` for pinning or reinstalling.
   No mirror configuration is required: when GitHub is unreachable the client automatically
   falls back to `https://gh-proxy.com/https://github.com` (downloads are still verified
   against `checksums.txt`). Set `PIPEWRIGHT_RELEASE_MIRROR` only if you want to pin a
   specific mirror — an explicitly configured mirror is used **exclusively** (no fallback).

Diagnostics CLI: `pwclient status`, `pwclient doctor`, `pwclient upgrade --check`. The client
never holds a node signing key — cluster APIs (`/api/mesh/*`) stay protected by node
signatures + ACLs; a client with the network secret only ever gets network-layer reach,
the same trust level as a full node.

Build and test the client: `make build-client` (Windows amd64/arm64, embedded UI),
`make build-client-all` (Windows/Linux/macOS), and `make client-e2e` (Linux: starts a real
client with a temporary data dir and runs the Playwright UI regression suite).

### Build from source

```bash
make build          # frontend build → go:embed → single static binary ./pipewright (pure Go, no CGO)
./pipewright --version
sh install.sh       # optionally install the built binary to /usr/local/bin (see "Install from a local build")
```

### Updating

Open **Settings → System** and click "Check for updates" to query the latest release; when a new version is available:

- **Binary deployment**: click "Update now" to auto-download the new version + verify checksum + replace + restart (requires write permission to the binary file; installing to `$HOME/.local/bin` avoids sudo, and a root systemd service installed via `SETUP_SERVICE=1` also satisfies this).
- **Source deployment** (git clone → `make build` → `sh install.sh`): update checks compare against the git upstream instead (`git fetch`, then compare the commit the running build was made from — falling back to the working-tree HEAD when build metadata is not injected, so a stale binary behind an already-pulled checkout is still reported); clicking "Update now" runs `git pull --ff-only` → `make build` → `install.sh` in a background job with live step/log display, then restarts the service automatically (or self-restarts when running bare). The repo root is recorded automatically by install.sh (env `PIPEWRIGHT_SOURCE_DIR` / a `.pipewright-source` marker next to the binary), and can also be set manually.
  To switch to the **one-click binary updates** instead (e.g. when the machine is too small for `make build`), just re-run the ① one-line install command — install.sh removes the source-deployment markers and the deployment becomes a binary deployment.
- **Docker deployment**: the container doesn't replace its own image; follow the prompt to run `docker compose pull && docker compose up -d` on the host (the data volume is preserved).

Updates don't hard-depend on GitHub: when it's unreachable, point **Settings → System → Upgrade Source** at a mirror (takes effect immediately), or set `PIPEWRIGHT_RELEASE_MIRROR` as a deployment-level fallback. Two mirror forms are supported: a **GitHub-path-compatible reverse proxy** (forwards `/repos/*` to api.github.com and the rest to github.com, e.g. nginx), or a **prefix-style public proxy** — just enter an address like `https://gh-proxy.com/https://github.com` and the check (api.github.com) and download (github.com) URLs are derived automatically.

### Configuration (environment variables)

A normal install only needs the first two; everything else has a sane default. The externally reachable base URL (used for signed approval links in notifications and PR status links) is configured at runtime in **Settings → HTTPS → Public URL** — no restart needed.

**Core**

| Variable | Description | Default |
|---|---|---|
| `PIPEWRIGHT_ADMIN_PASSWORD` | Initial admin password (optional, used only when bootstrapping). If unset, a strong random password is generated and written in plaintext to `admin_password.txt` (0600) in the data dir; logs only mention the path | empty (random) |
| `PIPEWRIGHT_ADMIN_PASSWORD_FILE` | Output path for the random initial password. Default: `admin_password.txt` next to the SQLite DB, or in the working directory for MySQL | derived from the data dir |
| `PIPEWRIGHT_MASTER_KEY` | Credential vault master key (base64-encoded 32 bytes); or use `PIPEWRIGHT_MASTER_KEY_FILE` to point to a file | vault disabled if unset |
| `PIPEWRIGHT_ADDR` | HTTP listen address | `:8080` |
| `PIPEWRIGHT_ADMIN_USERNAME` | Admin username on first launch | `admin` |
| `PIPEWRIGHT_TRUST_PROXY` | Trust forwarded headers (`X-Real-IP` first, then the first `X-Forwarded-For` hop) as the audit client IP (`1`/`true`/`yes`/`on`). Local proxies (loopback peer `127.0.0.1`/`::1`, e.g. the built-in platform-HTTPS nginx) are trusted without this flag; it only applies to **non-loopback** external proxies — leave off unless a trusted reverse proxy sits in front, otherwise anyone can forge audit source IPs | off |
| `PIPEWRIGHT_RELEASE_REPO` | Repo queried for update checks (change it for a fork) | `mylinkpi/pipewright` (injected at build time, follows the build repo; local `make build` falls back to `huangchengsir/pipewright`) |
| `PIPEWRIGHT_RELEASE_MIRROR` | Mirror base URL for self-upgrades (deployment-level fallback; configure at runtime under **Settings → System → Upgrade Source**, DB config wins) | empty (official GitHub) |
| `PIPEWRIGHT_RUNTIME` | Set `docker`/`source` to declare the deployment form (affects self-update mode); otherwise auto-detected (`/.dockerenv` / source-repo marker) | auto-detect |
| `PIPEWRIGHT_SOURCE_DIR` | Repo root for source deployments (written automatically by install.sh; set manually for hand-rolled source setups) | auto-detect |
| `PIPEWRIGHT_AUDIT_SINK` | Remote audit sink: an `http(s)://` endpoint, or any other value as a second local JSON Lines file path. Keeps audit records complete even if the local DB is wiped | none |

**Database**

| Variable | Description | Default |
|---|---|---|
| `PIPEWRIGHT_DB_DRIVER` | Database driver: `sqlite` or `mysql` | `sqlite` |
| `PIPEWRIGHT_DB` | SQLite database path (when driver=sqlite) | `pipewright.db` |
| `PIPEWRIGHT_DB_DSN` | MySQL DSN (required when driver=mysql) | none |

**Runs & builds**

| Variable | Description | Default |
|---|---|---|
| `PIPEWRIGHT_RUNNER` | Run executor: default DAG (orchestrates stages/script/deploy_ssh/notify per the canvas); set `legacy` to fall back to the old fixed flow | `dag` |
| `PIPEWRIGHT_BUILDER` | `auto` uses a real container build when docker/nerdctl/podman is found and falls back to a stub otherwise; `real` refuses to start without a container CLI; `stub` never touches containers | `auto` |
| `PIPEWRIGHT_MAX_CONCURRENT` | Global cap on simultaneously running runs (excess stays queued, FIFO). Per-project caps are configured in the UI | worker count (4) |
| `PIPEWRIGHT_RUNNER_SLOTS` | Default concurrent build slots per build machine (per-machine override in Settings > Servers; default 1 = serialized per machine) | 1 |
| `PIPEWRIGHT_ARTIFACT_DIR` | Artifact store directory (real jar/dist bytes) | `<db dir>/artifacts` |
| `PIPEWRIGHT_REPO_CACHE_DIR` | Local bare-mirror repo cache directory | `<db dir>/repos` |
| `PIPEWRIGHT_NO_REPO_CACHE` | `1` disables the repo cache (every build clones over the network) | off |
| `PIPEWRIGHT_CACHE_DIR` | Build dependency cache directory | `<db dir>/cache` |
| `PIPEWRIGHT_NO_BUILD_CACHE` | `1` disables build dependency caching (always a cold build) | off |
| `PIPEWRIGHT_NO_IMAGE_GC` | `1` keeps built images instead of garbage-collecting them | off |
| `PIPEWRIGHT_PAC_RUNTIME` | `1` forces pipeline-as-code on for **all** projects, ignoring the per-project toggle | off |
| `PIPEWRIGHT_CHAIN_MAX_DEPTH` | Max pipeline-chaining depth (hard stop against runaway chains) | `5` |

**Integrations**

| Variable | Description | Default |
|---|---|---|
| `PIPEWRIGHT_PR_STATUS` | `1` forces PR status reporting on for **all** projects, ignoring the per-project toggle | off |
| `PIPEWRIGHT_PR_STATUS_GITHUB_BASE` | GitHub API base URL (for GitHub Enterprise) | public GitHub |
| `PIPEWRIGHT_PR_STATUS_GITEE_BASE` | Gitee API base URL (for self-hosted Gitee) | public Gitee |
| `PIPEWRIGHT_NGINX_IMAGE` | Gateway nginx image (service registry). The official `nginx:stable-alpine` ships the stream module + Docker embedded DNS, so the default just works | `nginx:stable-alpine` |
| `PIPEWRIGHT_ACMESH_HOME` | Local directory where the embedded acme.sh engine is installed (ACME account keys, domain configs, issued certs) | `<db-dir>/acme` |
| `PIPEWRIGHT_CERT_SWEEP_INTERVAL` | How often the certificate scheduler scans for certs due for auto-renewal (Go duration, e.g. `30m`; `0` disables) | `1h` |

**Ops monitoring**

| Variable | Description | Default |
|---|---|---|
| `PIPEWRIGHT_ANOMALY_INTERVAL` | Anomaly detection interval in seconds; `0` disables the timer (manual checks still work) | `60` |
| `PIPEWRIGHT_ANOMALY_COOLDOWN` | Minimum seconds between repeat alerts for the same server×rule | `600` |
| `PIPEWRIGHT_METRICS_SAMPLE_INTERVAL` | Server metrics sampling interval in seconds (source of the trend charts); `0` disables sampling | `60` |
| `PIPEWRIGHT_METRICS_RETENTION_DAYS` | How many days of metric samples to keep | `7` |
| `PIPEWRIGHT_SSAR_SAMPLE_INTERVAL` | ssar machine-monitoring sampling interval in seconds; `0` disables sampling | `60` |
| `PIPEWRIGHT_SSAR_RETENTION_DAYS` | How many days of ssar samples to keep | `7` |
| `PIPEWRIGHT_SSAR_VERSION` | Pin the ssar release tag to install (blank = latest) | — |

## Pipeline as code (GitOps)

Commit your pipeline structure to `.pipewright.yml` in the repo — **same source of truth as your code, reviewable in a PR, evolving per branch** — instead of relying on implicit drift in the canvas.

- **Enable**: flip the "Pipeline as code" toggle on the project's pipeline page (per project).
- **Configurable file**: the path is not hardcoded to `.pipewright.yml` — the "Preview repo config" modal accepts any repo-relative path (e.g. `ci/pipeline.yml`) for an ad-hoc fetch & validate, and can persist it as the project default; runtime, preview and AI ops all read the project's configured path.
- **How it works**: once enabled, every run reads the configured pipeline file (default `.pipewright.yml` at the **repo root**) from the **branch being built** (falling back to the project default branch when the branch is empty), and the pipeline spec in that file drives the run. Different branches can carry different pipeline files. The file is fetched with the project's bound repo credential (ephemeral; no new exposure).
- **Variable declarations**: a top-level `variables:` block declares fields that cannot be decided in the repo (DB connection strings, service-registry base domains…; `name`/`description`/`required`/`secret`/`default`). After the preview fetch & validate succeeds, the declarations sync into the "Variables & cache" tab for filling in — secret values reference vault credentials and never enter the YAML or the DB. Reference them as `${NAME}` in any config string (e.g. `domain: ${APP}.${BASE_DOMAIN}`); substitution happens at execution time only, and a missing `required` variable fails the run with the names listed.
- **Never breaks a run**: if the file is **missing** → falls back to the pipeline configured in the canvas (UI); if it exists but is **invalid YAML** → also falls back to the stored canvas config.
- **Scope**: the YAML controls **pipeline structure only** (stages / jobs / `needs` / DAG layout). **Variables & cache and trigger rules** still come from the canvas (UI) settings — they are **not** in the YAML.
- **Schema** is the same one used by the platform's "Import from YAML" (`version` + `stages` → `jobs`; a job uses a nested `script:` block for `image`/`commands`/`env`/`workdir`).
- **Job types** available in both the canvas and the YAML: `git_source`, language-scoped builds `build_nodejs` / `build_java` / `build_golang` / `build_python` (plus legacy `build_frontend` / `build_backend`, still executed for existing pipelines), `script`, `build_image`, `push_image` (push an upstream image: bind its source `build_image` node via `artifactJob` — must be in the **same stage**, since the push runs inside that node; optional `registry` / `imageName` / `tag` / `credentialId` override the target, blank falls back to the built-in registry), `oss_upload` (upload an upstream node's file artifact to a configured object-storage account — Alibaba Cloud OSS; bind the source via `artifactJob`, optional `prefix` placeholders `{{runId}}`/`{{branch}}`/`{{commit}}`/`{{project}}` and `artifactName` glob; an optional path prefix set on the object-storage account itself is prepended to every uploaded key), deploys `deploy_ssh` (host deploy: releases + atomic `current` symlink + rolling batches + health gate + per-host auto-rollback) and `deploy_container` (image deploy: `docker pull` → swap container → health gate → rollback; common container options via structured keys `cpuLimit` / `memoryLimit` / `restartPolicy` / `envVars`, with free-form `runArgs` as escape hatch), `health_check` (real probing on selected targets now), `notify`, `templated`, `custom`. Deploy nodes bind an artifact **explicitly** via `artifactJob` (+ optional `artifactName` glob) — no silent "auto" picking; label selectors support `selectorMode: all|any` (AND/OR); rolling batches via `firstBatchSize` / `batchSize`; artifact packing is explicit via `artifactPackMode` / `tarLayout`.

```yaml
version: 1
stages:
  - id: stg_src             # needs references stages by id, so cross-stage deps need an explicit id
    name: Source
    kind: source
    jobs:
      - name: Source
        type: git_source
  - id: stg_build
    name: Build
    kind: build
    needs: [stg_src]
    jobs:
      - name: Run tests
        type: script
        script:
          image: golang:1.23
          commands:
            - go vet ./...
            - go test ./...
          env:
            CGO_ENABLED: "0"
          workdir: src/app
  - id: stg_deploy
    name: Deploy
    kind: deploy
    needs: [stg_build]
    gate: true              # manual approval gate
    when:
      branches: [main, release/*]
    jobs:
      - name: SSH deploy
        type: deploy_ssh
        config:
          targetEnv: prod
```

> You can also force pipeline-as-code on for **all projects** (ignoring the per-project toggle) via the global env var `PIPEWRIGHT_PAC_RUNTIME=1`, for back-compat / power users.

## Tech Stack

- **Backend**: Go · Chi (routing) · modernc/sqlite (pure Go, no CGO) + go-sql-driver/mysql · go-git (no host git dependency) · NaCl secretbox (vault) · argon2id + bcrypt · golang.org/x/crypto/ssh (agentless deployment) · coder/websocket (terminals) · aliyun-oss-go-sdk (Alibaba Cloud OSS uploads) · nginx (orchestrated on the gateway host) · acme.sh (self-hosted fork, embedded in the binary, issuing locally on the control node)
- **Frontend**: Vue 3 `<script setup>` · Vite · naive-ui · OKLCH dual theme · Monaco (read-only code browsing) · Vitest + Playwright · embedded into the binary via `go:embed`

Deliberately dependency-lean: the cron parser, DAG engine, DNS provider clients, artifact/build caches, and nginx.conf renderer are all in-tree rather than pulled in as libraries. The one deliberate SDK exception is object-storage uploads (`aliyun-oss-go-sdk`, Alibaba Cloud's official OSS SDK).

## Architecture

One process, ~45 domain packages. `internal/httpapi` is the only package that touches HTTP; every domain package is injected into it, and `cmd/pipewright/main.go` is the single wiring layer (including the adapters that keep otherwise-circular packages pointing one way).

```
single static binary (cmd/pipewright)
│
├─ foundation
│  ├── internal/config        env config + master key loading
│  ├── internal/store         DB open + migrations (sqlite / mysql dialects)
│  ├── internal/auth          auth + sessions + CSRF
│  ├── internal/vault         encrypted credential vault (secretbox)
│  ├── internal/oauth         OAuth app onboarding → token stored as a vault credential
│  ├── internal/audit         append-only audit + optional remote sink
│  ├── internal/mask          secret redaction (logs / diagnostics / notifications)
│  ├── internal/i18n          server-side localization of user-facing messages
│  └── internal/version       release check + one-click self-update
│
├─ pipelines
│  ├── internal/project       project onboarding + repo detection
│  ├── internal/pipeline      pipeline spec + build/deploy config + validation
│  ├── internal/pipelineyaml  YAML ↔ spec round-trip (import / export)
│  ├── internal/pacloader     pipeline-as-code loader (.pipewright.yml, per branch)
│  ├── internal/library       reusable templates + variable groups + custom nodes
│  ├── internal/trigger       webhook + branch filter + path filters
│  ├── internal/cron          5-field cron parser + minute-granularity scheduler
│  └── internal/chain         upstream→downstream chaining (loop-safe)
│
├─ execution
│  ├── internal/run           run model + worker pool + logs + artifacts + parameters
│  ├── internal/dag           pure DAG scheduling kernel (no I/O)
│  ├── internal/dagrun        DAG run orchestration (stage + job level, matrix expansion)
│  ├── internal/build         isolated container builds + images + stage executor
│  ├── internal/runner        build machine pool: project selectors + label/priority/affinity scheduling
│  ├── internal/repocache     local bare-mirror repo cache (incremental fetch)
│  ├── internal/buildcache    build dependency cache (branch + lockfile keyed)
│  ├── internal/artifactstore content-addressed artifact bytes
│  ├── internal/testreport    JUnit + Cobertura parsing
│  ├── internal/qualitygate   pure quality-gate evaluation
│  ├── internal/approval      manual approval gates (coordinator + persistence)
│  └── internal/retention     run data retention sweeper
│
├─ delivery
│  ├── internal/target        generic SSH exec/session layer (shared by deploy + ops)
│  ├── internal/deploy        SSH deploy execution + health gating + rollback
│  ├── internal/prstatus      PR / commit status reporting (GitHub / Gitee)
│  ├── internal/certmgmt      certificate management (acme.sh issuance/renewal + import)
│  ├── internal/dnsprovider   Cloudflare / DNSPod / Alibaba DNS (DNS-01 creds + records)
│  ├── internal/objectstore   object-storage accounts (Alibaba Cloud OSS; pipeline artifact uploads)
│
├─ observability
│  ├── internal/notify        multi-channel notifications + event routing + templates
│  ├── internal/anomaly       configurable threshold detection + alerts
│  ├── internal/metrics       server metric time series (trend charts)
│  ├── internal/dora          DORA metrics + performance bands
│  └── internal/ai            optional AI: diagnosis, repo analysis, run diff, risk
│
├── internal/httpapi          the sole outward HTTP surface (~188 routes)
└── web/                      Vue 3 frontend (embedded via go:embed)
```

## Project Status

✅ **Officially released** and under active iteration — see the latest version in [Releases](https://github.com/MyLinkPi/pipewright/releases) (tag-driven releases: 6-platform binaries + ghcr multi-arch images). Already running in real production, carrying builds, deployments, and daily ops for multiple projects.

## Contributing

PRs and issues welcome! Before you start, please read [CONTRIBUTING.md](CONTRIBUTING.md) (environment setup / testing / commit conventions) and follow the [Code of Conduct](CODE_OF_CONDUCT.md). For security vulnerabilities, please use the private channel described in [SECURITY.md](SECURITY.md).

## License

MIT — see [LICENSE](LICENSE).

---

<div align="center">
<sub>Pipewright — CI, deployment, and ops in a single binary.</sub>
</div>
