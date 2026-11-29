# Repository guidelines

This repository provides a generic, lightweight GitHub Actions runner for Docker/OrbStack.

- Keep the controller and runner strictly generic: no project-specific service adapters, database SQL, application environment variables, or business workflows.
- Keep language and build optimizations generic (preinstalled toolchains, Go/npm/pip caches, CoW templates, egress proxy).
- Reuse `ci-work-linux-arm64` for controller workspaces and `ci-deps-linux-arm64-cache` for optional dependency caches; never mount the volume root or sibling job directories into a worker.
- Clean up any temporary test containers, networks, or directories created during verification, and never globally prune shared host resources.
