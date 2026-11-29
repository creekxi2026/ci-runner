# ci-runner

Lightweight, on-demand Linux ARM64 GitHub Actions runners for Docker/OrbStack, powered by the official non-Kubernetes [scale-set client](https://github.com/actions/scaleset).

## What it provides

- **On-demand ephemeral jobs**: Only the lightweight Go controller runs while idle. Each job gets an isolated runner container, a public-only HTTP/CONNECT egress proxy, and a private internal IPv4/IPv6 network.
- **Per-job isolation & bounded resources**: Read-only root filesystems, all capabilities dropped on workers (`cap_drop: ALL`, `no-new-privileges`, no Docker socket, no `sudo`), Docker `init` process reaping, and per-pool concurrency caps (`RUNNER_MAX_JOBS`, 1..3).
- **Disk-backed workspaces with CoW templates**: Jobs mount private `home` and `tmp` subpaths from the shared local Docker volume `ci-work-linux-arm64`. Runner files are cloned per job via Linux `FICLONE` reflinks (with automatic byte-copy fallback).
- **Preinstalled toolchains & generic language caches**:
  - Pinned Go `1.26.9` and Node `24.14.0` pre-seeded into `RUNNER_TOOL_CACHE` for offline `setup-go` / `setup-node` reuse, plus `GOPROXY=https://goproxy.cn`.
  - Optional shared persistent dependency cache (`DEPENDENCY_CACHE_MODE=trusted-manual`) for `GOMODCACHE`, `GOCACHE`, `npm` (`_cacache`), `PIP_CACHE_DIR`, and `CI_JEST_CACHE_DIR`.
  - Optional immutable CoW dependency/tool seeds (`DEPENDENCY_CACHE_SEED`, `TOOLS_SEED`) for mixed-event fleets where shared writable caches stay off.
- **Optional upstream proxy & DoH**: Set `PUBLIC_EGRESS_UPSTREAM_PROXY` (e.g. `http://host.docker.internal:7897`) and/or `PUBLIC_EGRESS_DOH_URL` (e.g. `https://dns.alidns.com/resolve`) for per-job egress without changing host/OrbStack DNS.

## Quick start

Requirements: an ARM64 Linux Docker daemon (OrbStack on Apple Silicon), Docker Compose, and a repository admin token for GitHub Actions scale-sets.

1. Download `compose.yaml` and `env.txt` from a successful `Cloud ARM64 images` workflow artifact and rename `env.txt` to `.env` (or start from [.env.example](.env.example)).
2. Set `GITHUB_CONFIG_URL` and `SCALE_SET_NAME` in `.env`. Create `.secrets/github-token` with mode `0600`.
3. Pull the pinned controller/runner pair, ensure `ci-work-linux-arm64` exists, and start the controller:

```sh
set -a; . ./.env; set +a
docker compose pull
docker pull "$RUNNER_IMAGE"
docker volume create ci-work-linux-arm64
docker compose up -d
```

Use your `SCALE_SET_NAME` in `runs-on`.

## Configuration reference

| Variable | Default | Purpose |
|---|---|---|
| `GITHUB_CONFIG_URL` | *(required)* | Target GitHub repository URL (`https://github.com/OWNER/REPO`). |
| `SCALE_SET_NAME` | `ci-mac-arm64-smoke` | Scale-set label used in workflow `runs-on`. |
| `CONTROLLER_IMAGE` / `RUNNER_IMAGE` / `IMAGE_REVISION` | *(required)* | Digest-pinned image pair and matching 40-char git SHA from the build artifact. |
| `RUNNER_MAX_JOBS` | `3` | Independent concurrency quota for this deployment (`1..3`). |
| `RUNNER_ALLOWED_EVENTS` | `workflow_dispatch` | Comma-separated allowlist (`workflow_dispatch`, `push`, `pull_request`, `pull_request_target`, `schedule`). |
| `RUNNER_IDLE_TIMEOUT_SECONDS` | `300` | Unassigned runner idle reclamation timeout. |
| `RUNNER_MAX_LIFETIME_SECONDS` | `3600` | Absolute per-job lifetime ceiling from container creation. |
| `DEPENDENCY_CACHE_MODE` | `off` | Set `trusted-manual` on a `workflow_dispatch`-only pool to mount shared Go/npm/pip/Jest cache. |
| `DEPENDENCY_CACHE_TRUST_LANE` | *(empty)* | Required label scope when `DEPENDENCY_CACHE_MODE=trusted-manual`. |
| `DEPENDENCY_CACHE_VOLUME` | `ci-deps-linux-arm64-cache` | Persistent Docker volume name for shared dependency caches. |
| `DEPENDENCY_CACHE_SEED` / `TOOLS_SEED` | *(empty)* | Optional SHA256 immutable CoW seed identities (require `DEPENDENCY_CACHE_MODE=off`). |
| `PUBLIC_EGRESS_UPSTREAM_PROXY` | *(empty)* | Optional credential-free HTTP proxy for per-job public egress. |
| `PUBLIC_EGRESS_DOH_URL` | *(empty)* | Optional HTTPS JSON DNS resolver for per-job public egress. |

## Dependency cache layout

When `DEPENDENCY_CACHE_MODE=trusted-manual` is enabled on a manual-only fleet (or prepared via `profiles/cache`), `cache-env.sh` wires up standard package-manager caches on `/opt/ci-cache`:

| Persistent subdirectory | Job environment |
|---|---|
| `data/npm/_cacache` | Symlinked into `$HOME/.npm/_cacache` (`npm_config_prefer_offline=true`) |
| `data/gomod` | `GOMODCACHE=/opt/ci-cache/gomod` |
| `data/go-build/<os>-<arch>-<go>-<abi>` | `GOCACHE` |
| `data/pip` | `PIP_CACHE_DIR=/opt/ci-cache/pip` |
| `data/jest/node<major>` | `CI_JEST_CACHE_DIR` |
| `data/tools` | Optional read-only `/opt/ci-tools` |

For mixed-event fleets (`push`/`pull_request`), leave `DEPENDENCY_CACHE_MODE=off` and optionally publish an immutable snapshot with `profiles/cache/publish-seed.py` so each job gets private CoW copies of `npm/_cacache`, `go/pkg/mod`, and `.cache/go-build`.

## Network & diagnostics

Job `INPUT`/`OUTPUT` chains are deny-by-default; outbound traffic goes through the job's HTTP/CONNECT proxy (public TCP/80 and TCP/443 only). DNS responses are checked to reject private/non-public IP addresses before dialing the verified numeric IP. Finished-job proxy close records are bounded, sanitized, and logged before proxy deletion; see [docs/proxy-diagnostics.md](docs/proxy-diagnostics.md).

## Image publication & testing

`.github/workflows/images.yml` builds and digest-publishes `ghcr.io/<owner>/ci-runner-controller` and `ghcr.io/<owner>/ci-runner-runner` for `linux/arm64`, verifies the offline toolcache and shared-work lifecycle, promotes `:latest`, and uploads the coherent `deployment-<sha>` artifact.

Run local verification:

```sh
go test -race ./...
go vet ./...
python3 -m unittest discover -s tests -v
```
