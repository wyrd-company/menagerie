---
title: How the Workspace API and jobs work
order: 23
product: menagerie
---

This page explains the architectural rules behind Menagerie's HTTP Workspace API: how authentication and cross-origin protection work, why jobs are serialized per workspace in memory, how Server-Sent Events replay safely, and how opaque Toha interview sessions round-trip through clients.

For endpoint-by-endpoint details, see the [Workspace HTTP API reference](reference/workspace-api.md).

## Session authentication and cross-origin protection

Menagerie authenticates browser and API callers through OpenID Connect authorization code flow with PKCE (`S256`) at `/auth/login`, checking that the signed-in user belongs to the `menagerie_managers` group:

- **Cookie names and lifetime:** With an `https://` `oidc.redirect-url`, the session cookie is `__Host-menagerie-session` (`HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`, session-scoped). With `http://`, it is `menagerie-session` without `Secure`. Sessions live only in the controller's memory, so restarting it signs every client out and returns `401 unauthenticated` until re-authenticated.
- **Public routes:** Only `GET /healthz`, `GET /auth/login`, `GET /auth/callback`, `POST /auth/logout`, and `GET /auth/signed-out` work without a session.
- **Cross-origin protection:** All non-safe methods (`POST`, `PUT`, `PATCH`, `DELETE`) pass through `CrossOriginProtection`. Requests carrying `Sec-Fetch-Site` other than `same-origin`/`none`, or an `Origin` header whose host differs from `Host` (and is not the configured `oidc.redirect-url` origin), are rejected with `403 cross-origin-request`. Non-browser clients sending matching `Origin` and `Sec-Fetch-Site: same-origin` headers (or omitting both headers) are accepted.

## Single-job concurrency and in-memory job storage

Every mutating workspace operation (`start`, `stop`, `rebuild`, `create`, `upgrade`, `change-answers`, `commit`, `apply-branch`, `delete`, `apply-policies`, `move-backup`, `move`, `remove-copy`) runs asynchronously as a job started via `POST /api/jobs`:

- **One active job per workspace:** Menagerie acquires the workspace's job slot before returning `202 Accepted`. A concurrent request for the same workspace receives `409 workspace-busy` with `activeJobId`, while jobs on other workspaces proceed in parallel. The slot is released when the job finishes, before the terminal `result` event closes the stream.
- **Host routing:** Each job names its host. For `create`, pass `host` when more than one host is approved. Other workspace operations use the workspace's assigned host. `move` takes the host that the workspace moves to, and its job's `host` changes when the workspace has moved. `remove-copy` takes the host holding the folder.
- **Non-job endpoints:** `POST /api/workspaces/{name}/t3-code-pairing-tokens` does not acquire the job slot and works even while a job is active.
- **In-memory lifetime:** Jobs and their event logs live in memory on the agent and are sent to the controller. A controller restart clears its view until agents reconnect and replay the jobs they still know. An agent restart loses its job history and a known unfinished job can fail as `agent-restarted`.

## Server-Sent Events and replay

`GET /api/jobs/{id}/events` streams `text/event-stream` events where each event has a sequential integer `id` starting at `1`, an `event` name (`state`, `log`, `interview`, or `result`), and one line of JSON `data`:

- Reconnecting clients pass `Last-Event-ID` (header) or `lastEventId` (query parameter) to replay only unseen events.
- Menagerie sends no keepalive frames and enforces no stream deadline; the stream closes cleanly immediately after emitting the terminal `result` event.

## Opaque interview sessions

`create` and `upgrade` jobs enter state `waiting-for-answers` and emit `interview` events containing `{"session","state","document","warnings"}`. When answering via `POST /api/jobs/{id}/answers`:

- Clients must echo `session` back **byte for byte** without mutating numbers or fields (Menagerie's web client preserves the raw JSON text of `session` directly). A stale or modified session returns `409 session-mismatch` while the job stays waiting.
- An answer exceeding the 64 MiB agent message limit returns `answer-too-large` and the job keeps waiting.
- Only one answer request (or `POST /api/jobs/{id}/cancel` for waiting creates) is processed at a time.
- Job time limits pause while a job is in `waiting-for-answers`, and interviews never expire.

## Stable error envelope

Every HTTP error response from `/api/` returns JSON in the envelope `{"error":{"kind","message"}}`, where `kind` is a stable kebab-case identifier suitable for programmatic handling. Certain errors include one extra structured field: `activeJobId` on `workspace-busy`, and `check` on `template-check-failed` or `backup-repository-check-failed`.
