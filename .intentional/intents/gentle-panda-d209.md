---
menagerie: minor
---

Take over an existing install. An install whose configuration gives up `oidc` and names a controller with `controller` becomes an agent, and hands over its workspaces, templates, backup repositories and policy settings once a manager approves it. No container is stopped or rebuilt, and commits and backups go on before and after. When a workspace on another host has the same name, or the host lacks a credential, the takeover waits and `GET /api/hosts` says why in `takeover`; `POST /api/hosts/{name}/takeover` confirms it. A folder whose name another host's workspace has is not backed up from then on. Both had pushed to one backup branch, so send a `commit` job once for the workspace that keeps the name. Until then a job for that host is refused as `takeover-waiting`. The earlier database is kept as `menagerie.db.taken-over`, and that of 0.6.2 as `menagerie.db.before-split`, for a way back.
