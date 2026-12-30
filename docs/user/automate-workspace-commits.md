---
title: Commit a workspace over its Unix socket
order: 22
product: menagerie
---

When `workspace-socket` is enabled in Menagerie's configuration, each workspace devcontainer mounts `/run/menagerie` read-only with `/run/menagerie/workspace.sock` and the standalone CLI `/run/menagerie/bin/workspace-commit`. Each socket serves only its own workspace and needs no authentication token.

For the full OpenAPI schema, see the [Workspace socket API reference](reference/workspace-socket.md) or download [workspace-socket.openapi.yaml](reference/workspace-socket.openapi.yaml). For the built-in CLI wrapper, see the [workspace-commit CLI reference](reference/workspace-commit.md).

## Send a commit request over the Unix socket

Send `POST /v1/commits` over `$MENAGERIE_WORKSPACE_SOCKET` (default `/run/menagerie/workspace.sock`) with a JSON body matching [workspace-commit-request.json](examples/workspace-commit-request.json):

```json
{
  "message": "feat: add workspace build scripts"
}
```

Example with `curl`:

```sh
curl -fsS --unix-socket "${MENAGERIE_WORKSPACE_SOCKET:-/run/menagerie/workspace.sock}" \
  -H "Content-Type: application/json" \
  -d '{"message":"feat: add workspace build scripts"}' \
  http://workspace/v1/commits
```

The request blocks until the commit and backup job finishes (bounded by `job-limits.operations.commit` or `job-limits.default` if configured) and returns `200 OK` with a `CommitResult`:

```json
{
  "jobId": "job-42",
  "state": "succeeded",
  "commit": "3f9a1c0...",
  "changed": true,
  "pushed": true,
  "error": null
}
```

## Handle rate limits, busy workspaces, and shutdown

Socket refusals return `{"error":{"kind",...}}` without free-form error text:

- **`409 Conflict` (`workspace-busy`):** another job holds the workspace slot (`activeJobId` identifies it), or, without `activeJobId`, Menagerie restarted while it moved the workspace's backups and does not know yet where they go, or it cannot use its workspace root now. Wait and retry later.
- **`409 Conflict` (`workspace-moving`):** the workspace is being [moved to another host](move-workspaces.md). Retry when it has moved.
- **`429 Too Many Requests` (`rate-limited`):** the workspace committed within `workspace-socket.min-interval`. Read the `Retry-After` HTTP header (or `error.retryAfterSeconds`) and wait that many seconds before retrying.
- **`503 Service Unavailable` (`shutting-down`):** Menagerie is stopping. If `error.jobId` is present, a commit job had already started before shutdown; retry once Menagerie is back.
- **`400 Bad Request` (`invalid-message` / `invalid-request`):** message is blank, exceeds 4096 UTF-8 bytes, contains a NUL byte, or body exceeds 16 KiB.

When integrating from shell scripts or agent hooks inside a devcontainer, prefer calling `/run/menagerie/bin/workspace-commit -m "<message>"`, which maps these statuses to exit codes `0`–`4` automatically.
