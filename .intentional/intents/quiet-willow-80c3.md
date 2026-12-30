---
menagerie: minor
---

Upgrade the controller and every agent together. This version changes the messages between them, so a host on another version keeps its workspaces and backups running, but managers cannot start jobs on it until it has the same version.

Change a workspace's answers without upgrading it. **Change answers** on the workspace's row asks every question of the template version it has again, with the current answers filled in, then merges, backs up and rebuilds. API clients start it with `change-answers`, which has its own limit in `job-limits.operations.change-answers`.

Get a T3 Code pairing URL together with the pairing token when the container's caddy-docker-proxy labels name the workspace's T3 Code address. The pairing token response has a new `url` member, null when no address is known.

See the version of Menagerie in the footer, or read it from `GET /api/version`.
