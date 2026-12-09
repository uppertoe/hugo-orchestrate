# hugo-orchestrate

A small-footprint static-site orchestrator: a single Go binary that builds
Hugo sites from Git on GitHub webhooks and publishes each atomically to its
own output directory for a separate Caddy to serve.

hugo-orchestrate is a shared service of Backbar, a platform that lets small organisations run small, secure and inexpensive apps built largely with AI help. Any
Backbar instance may run it, and it holds no instance's content.
[How it fits together](https://github.com/uppertoe/vps-base-template/blob/main/design-docs/how-it-fits-together.md) describes the whole platform.

This is the Go rewrite specified in [GO_REWRITE_PLAN.md](GO_REWRITE_PLAN.md).
It is designed to run as a hardened Docker Compose app on a Backbar server, a
Theatre made from
[server-instance-template](https://github.com/uppertoe/server-instance-template).

## How it works

```
GitHub push ──▶ POST /webhook/{slug} ──▶ coalescing queue ──▶ build pipeline
                (HMAC, size, replay,      (per-site serial,    git fetch → hugo →
                 ref/branch gates)         global cap)         validate → content check →
                                                               atomic publish)
                                                                      │
                                              Caddy serves ◀── OUTPUT_ROOT/<publish_dir>/
```

- **Webhooks are the only ongoing trigger** (GitHub only). Every site also
  builds once unconditionally at startup; `/readyz` flips to 200 after that
  first pass.
- **Per-site build coalescing**: overlapping triggers collapse into "run now,
  then once more"; the same site never builds twice concurrently. A global
  semaphore caps concurrent builds across sites.
- **Atomic publish**: builds are staged on the destination filesystem and
  swapped into the live name with a same-FS rename — readers never see a
  half-copied site, even when work and output are on different mounts. A
  failed swap restores the previous version; an empty build is refused.
- **Content check before publishing**: `internal/contentcheck` reads the
  finished build and refuses anything that could run script in a reader's
  browser: inline scripts, scripts that are not files of the build, event
  attributes, `javascript:` and non-image `data:` addresses, `srcdoc`,
  `<base>`, CDATA, and SVG or XML that could run script or load another
  document. A refused build is never published; the last good build stays
  live, the state (`/status`) records `refused` with the findings, and an
  ntfy alert goes to `ORCH_ALERT_NTFY_URL` once per commit. A check that
  cannot finish refuses the build too, and so does a file over 8 MiB that
  would need reading or a tag with more than 256 attributes, which keep the
  check's memory well inside the container's limit. A refused build is
  removed at once. `build.content_check: warn` publishes
  and records the findings instead, for a site whose pages still carry inline
  script. `go run ./cmd/contentcheck public/ https://site.example.org` shows
  what the check would refuse in a local build.
- **Multi-version Hugo**: versions from `deploy/hugo-manifest.txt` are
  downloaded, checked against the SHA-256 pinned in
  `deploy/hugo-checksums.txt`, and baked into the image at build time. Sites
  pick a version with `build.hugo_version`; a missing version fails startup.
- **Private repos over HTTPS tokens only** (no SSH). Tokens are injected via
  `GIT_CONFIG_*` environment variables — never argv, URLs, or disk — scoped to
  the repo's origin host, and redacted from error output.

### Explicitly out of scope (v1)

- Polling triggers, SSH auth, custom build commands, non-GitHub webhooks.
- **Hugo Modules** (`hugo mod`): requires the `go` toolchain, network egress
  and a writable module cache at build time, contradicting the read-only /
  offline runtime. Only **git-submodule and vendored themes** are supported.
  Cross-host *private* submodules also need credential handling that v1
  doesn't provide (same-host private submodules work).

### Hugo's security policy

The orchestrator sets Hugo's security policy for every build through Hugo's
`HUGO_SECURITY_*` environment overrides. Hugo applies those after the site's
own configuration, so a site's `hugo.toml` cannot widen the policy.

- Hugo may run only `git`, for sites that set `enableGitInfo`, and `git`
  sees only `PATH` and `HOME`.
- Templates may read only `HUGO_*` variables with `getenv`.
- `resources.GetRemote` may fetch only from `https://cdn.jsdelivr.net/` and
  `https://unpkg.com/`, the two CDNs the Hextra theme uses, and only with GET.
- Inline shortcodes are off.

A site that needs PostCSS, Dart Sass, AsciiDoc or another CDN will not build
until `SecurityPolicy` in `internal/build/hugo.go` is widened and a new image
is released.

### Sites that gather content from other repos

A site can pull content from other repos as git submodules and mount them
with Hugo's `module.mounts` (local mounts need no `go` toolchain). With
`build.submodules_remote: true`, each build checks the submodules out at the
tip of their tracking branch (`git submodule update --remote`), so a push to
a content repo reaches the site without bumping the pointer in the site repo.
Point the content repo's webhook at the site's `/webhook/<slug>` with the
site's secret; the push must be to the branch named in `sites.yaml`.

## Configuration

### Environment (`ORCH_*`)

Durations use Go syntax (`90s`, `10m`, `1h`).

| Var | Default | Notes |
|-----|---------|-------|
| `ORCH_STATIC_ROOT` | `/srv/static` | Shared parent for work + output. |
| `ORCH_OUTPUT_ROOT` | `${STATIC_ROOT}/www` | Live site roots (Caddy reads this). |
| `ORCH_WORK_ROOT` | `${STATIC_ROOT}/work` | Repos, builds, caches, state. |
| `ORCH_SITES_CONFIG` | `/config/sites.yaml` | Site definitions. |
| `ORCH_WEBHOOK_LISTEN` | `0.0.0.0:8080` | HTTP bind address. |
| `ORCH_LOG_LEVEL` | `info` | `debug`/`info`/`warn`/`error` (JSON via `log/slog`). |
| `ORCH_MAX_CONCURRENT_BUILDS` | `1` | Global build cap. Every site is built at startup, so raising this runs that many Hugo builds at once; on a small VPS that is the main memory risk. |
| `ORCH_BUILD_TIMEOUT` | `10m` | Per-build wall clock. |
| `ORCH_GIT_TIMEOUT` | `2m` | Per git operation. |
| `ORCH_OPERATION_RETRIES` | `2` | Retries (git sync, publish) with exponential backoff. |
| `ORCH_RETRY_BACKOFF` | `1s` | Base backoff. |
| `ORCH_BUILD_RETENTION_COUNT` | `5` | Build dirs kept per site. |
| `ORCH_SHUTDOWN_GRACE` | `30s` | Drain window on SIGTERM. |
| `ORCH_WEBHOOK_MAX_BODY_BYTES` | `262144` | Reject larger payloads. |
| `ORCH_WEBHOOK_REPLAY_WINDOW` | `10m` | Delivery-ID dedupe window (in-memory; restart clears it). |
| `ORCH_HUGO_MANIFEST_PATH` | `/etc/orchestrator/hugo-manifest.txt` | Installed-version source of truth. |
| `ORCH_HUGO_BIN_ROOT` | `/opt/hugo` | `<root>/<version>/hugo`. |
| `ORCH_HUGO_MEMORY_LIMIT` | _(unset)_ | Soft heap ceiling for the Hugo subprocess, passed as `GOMEMLIMIT` (e.g. `768MiB`). Hugo collects harder near the limit rather than being killed at it. |
| `ORCH_ALERT_NTFY_URL` | _(unset)_ | An ntfy topic URL that is told when the content check refuses a build. Unset sends no alert. |
| `ORCH_ALERT_NTFY_TOKEN` | _(unset)_ | The topic's bearer token, if it needs one. |

### `sites.yaml`

```yaml
sites:
  - slug: docs                       # required, unique, ^[a-z0-9][a-z0-9_-]*$
    repo: https://github.com/org/docs-site.git   # HTTPS only
    branch: main                     # default: main
    publish_dir: docs                # default: slug; must be unique across sites
    hugo_env: production             # default: production
    base_url: https://docs.example.com/   # optional → --baseURL
    auth:
      token_env: DOCS_GIT_TOKEN      # omit auth entirely for public repos
    build:
      hugo_version: 0.171.1          # default: manifest's first line; must be listed there
      timeout: 8m                    # default: ORCH_BUILD_TIMEOUT
      submodules_remote: false       # true: submodules follow their branch tip
      content_check: enforce         # default: enforce (refuse); warn publishes and records findings
    webhook:
      provider: github               # only value
      secret_env: DOCS_WEBHOOK_SECRET
```

Foot-gun guards, enforced at startup:

- `token_env`/`secret_env` set but resolving **empty is a hard error** — never
  a silent anonymous fallback.
- Duplicate `slug` or `publish_dir` across sites is a hard error.
- A site without a webhook block starts with a loud warning: it will only
  ever get the startup build.

### HTTP surface

- `POST /webhook/{slug}` — GitHub push webhooks (HMAC-SHA256 signature, body
  size limit, delivery-ID replay window, `ref`-matches-branch gate; `ping`
  returns 200, other events 202-ignored).
- `GET /healthz` — liveness (always 200 once serving). The compose
  healthcheck runs `orchestrator -healthcheck`, which probes this endpoint
  over loopback (the image ships no curl/wget).
- `GET /readyz` — 200 after the initial build pass.
- `GET /status` — JSON summary of each site's last build. Not routed
  publicly: the bundle's `hooks.<domain>` routes put it behind the gateway's
  Hooks app.

## Deploying on server-instance-template

The bundled app is self-provisioning: published output and build scratch live
on named volumes (`orchestrator_www` / `orchestrator_work`) that a one-shot
init container chowns to 65532 on first start, and every site builds once at
container start — there are no host directories to prepare, and a rebuilt
server repopulates itself. (If you bind-mount a host directory over
`/srv/static` instead, chown it `65532:65532` yourself.)

1. Copy `deploy/apps/orchestrator/` into your server repo as
   `apps/orchestrator/`. A server made from server-instance-template already
   has a copy there, switched off; its `README.md` says how to switch it on.
   Caddy's read access to the output is already wired: the app compose
   carries a partial `caddy:` stanza mounting `orchestrator_www` read-only at
   `/srv/www`, which Compose include-merges into the scaffold's base. Don't
   add a `networks:` block; the renderer generates a private
   `orchestrator_proxy` network.
2. Add the first site. Its `make snippet` (in a site made from
   vps-static-site-template) prints the entry for `sites.yaml`, the site block
   for `orchestrator.caddy` and the commands below. The orchestrator refuses
   to start with no sites, so the app is switched on together with its first
   site. `orchestrator.caddy` defines the `error_pages` snippet that every
   site block imports, and the `hooks.<domain>` routes for the webhooks.
3. Store the settings encrypted, from the server repo; the deploy turns
   `secrets/apps/orchestrator/.env.sops` into `apps/orchestrator/.env`. Never
   write a `.env` on the server. `.env.example` lists the names.
   - `SITES_GIT_TOKEN` reads the private site repositories. Create a
     fine-grained GitHub token limited to those repositories, with read-only
     access to Contents, note its expiry date, and store it with
     `bash scripts/set-app-secret.sh orchestrator SITES_GIT_TOKEN --prompt`.
     A site whose repository is public needs no token: remove its `auth:`
     block.
   - Each site's webhook secret is generated once and goes both into the
     encrypted settings and onto the site's GitHub webhook. The site's
     `make snippet` prints a command that does both without showing it.

   Store the settings **before** the deploy that adds the site: a
   `token_env` or `secret_env` that resolves empty is a hard startup error.
4. Add the include line `- apps/orchestrator/docker-compose.yml` to the root
   `docker-compose.yml`, re-render the routes with
   `bash scaffold/docker/render-caddy-routes.sh`, and commit
   `apps/orchestrator`, `secrets/apps/orchestrator`, `docker-compose.yml` and
   `.generated`. The server deploys the push. Point DNS for `hooks.<domain>`
   and each site's address at the server. `/readyz` returns 200 once the
   first build pass has published every site, and `https://hooks.<domain>/status`
   shows each site's last build to anyone with the Hooks app's User role on
   the gateway.

`deploy/check-bundle.sh` installs the bundle into a fresh copy of
server-instance-template with one example site and runs that server's
checks over it; CI runs it on every push.

Backups: everything on both volumes is re-derivable — sites rebuild from
their source repos at startup and on the next push — so this app needs no
entry in the template's restic backup set.

Operational notes:

- **Run exactly one instance per output volume.** The queue and replay cache
  are in-memory and publishes would race; a `flock` on `WORK_ROOT/.lock`
  enforces this at startup.
- The container runs non-root (65532), read-only rootfs, all capabilities
  dropped. Build scratch (git checkouts, Hugo caches) lives on the work
  volume — tmpfs `/tmp` alone is not sufficient — and the reverse proxy
  mounts only the output volume, never checkouts or build scratch.
- Published files are world-readable (Hugo defaults), so the separate Caddy
  container can serve them under a different uid.
- Config changes are picked up on container restart only. The server's
  deploy recreates the container when `sites.yaml` or its settings change.

## Local development

```bash
go test -race ./...
docker compose -f deploy/docker-compose.local.yml up --build
# http://localhost:8080/healthz, sites at http://localhost:8088/<publish_dir>/
```

The local stack builds the sites in `deploy/sites.local.yaml`.

## Layout

```
cmd/orchestrator/        wiring, flock, signal handling, graceful shutdown
internal/config/         env + sites.yaml parsing & fail-fast validation
internal/hugo/           installed-version catalog (manifest → binary path)
internal/gitsource/      shallow fetch + submodules over HTTPS (shell out to git)
internal/build/          hugo invocation + output validation
internal/publish/        atomic publish, EXDEV staging, retention, orphan sweep
internal/queue/          per-site coalescing + global semaphore
internal/orchestrator/   pipeline: git → build → validate → publish → state
internal/webhook/        HTTP handlers, HMAC verify, replay cache
internal/state/          per-site state JSON (slug/reason/commit/duration/status)
deploy/                  Dockerfile, hugo installer + manifest, compose, Caddy snippet
```
