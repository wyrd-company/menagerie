---
title: Call the Workspace API
order: 20
product: menagerie
---

In this tutorial, we download Menagerie's published OpenAPI definition, authenticate an HTTP client with a manager session cookie, list workspaces, start a workspace job on `sample-space` (the workspace created in [Create your first workspace](first-workspace.md)), and stream its Server-Sent Events until the job completes.

For the authentication model and job lifecycle rules behind these endpoints, read [How the Workspace API and jobs work](api-model.md). For every endpoint and schema, see the [Workspace HTTP API reference](reference/workspace-api.md).

## Prerequisites

- A running Menagerie instance (for example `https://menagerie.example.test`) with an account in `menagerie_managers`.
- A workspace in that instance (such as `sample-space` from [Create your first workspace](first-workspace.md)).
- Node.js 26 or `curl`.

## 1. Download the OpenAPI definition and sample payloads

First, download the generated OpenAPI specification and valid sample payloads published alongside these pages:

- OpenAPI 3.1 definition: [workspace-api.openapi.yaml](reference/workspace-api.openapi.yaml)
- Sample job request: [start-job.json](examples/start-job.json)
- Sample backup repository registration check: [register-backup-repository.json](examples/register-backup-repository.json)
- Complete runnable client script: [api-client.mjs](examples/api-client.mjs)

## 2. Export your Menagerie origin and manager session cookie

Every `/api/` route requires a manager session cookie obtained by signing in through `/auth/login` as a member of `menagerie_managers`:

- On an HTTPS deployment (`oidc.redirect-url` starts with `https://`), the cookie is named `__Host-menagerie-session`.
- On a local HTTP instance (`oidc.redirect-url` starts with `http://`), the cookie is named `menagerie-session`.

Sign in to Menagerie in your browser, copy your session cookie value from your browser's developer tools (Application/Storage → Cookies), and export it along with your Menagerie origin. Replace `<menagerie-origin>` with your instance origin (for example `https://menagerie.example.test`) and `<session-id>` with your copied cookie value:

```sh
export MENAGERIE_URL="<menagerie-origin>"
export MENAGERIE_COOKIE="__Host-menagerie-session=<session-id>"
```

If your Menagerie instance uses plain HTTP (for example in a local test environment), set `MENAGERIE_COOKIE="menagerie-session=<session-id>"` instead.

## 3. List workspaces

Now we call `GET /api/workspaces` to verify our session cookie and pick the workspace we want to operate on:

```sh
curl -fsS -H "Cookie: $MENAGERIE_COOKIE" "$MENAGERIE_URL/api/workspaces"
```

Notice the JSON envelope containing the `workspaces` array, with each workspace's `name`, `host`, `state`, `template`, `backupRepository`, `policies`, and `activeJob`:

```json
{
  "workspaces": [
    {
      "name": "sample-space",
      "host": { "name": "build-host", "connected": true, "reportedAt": "2026-01-12T10:00:00Z" },
      "state": "running",
      "containerId": "...",
      "activeJob": null,
      "policies": ["sample-workspace"],
      "needsChoice": [],
      "selectionRevision": 1,
      "appliedRevision": 1,
      "applyFailure": null,
      "selectionImported": true,
      "xolotlKey": "host-sample/sample-space",
      "template": { "id": "workspace-kit", "name": "Workspace kit" },
      "backupRepository": { "id": "example-backups", "name": "Example backups", "url": "ssh://git@git.example.com/example-org/backups.git" },
      "appliedVersion": "1.0.0",
      "appliedCommit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "needsUpgrade": false
    }
  ]
}
```

Export the workspace name you chose from the list (for example `sample-space`):

```sh
export MENAGERIE_WORKSPACE="sample-space"
```

## 4. Start a workspace job

Now we submit `POST /api/jobs` using the `JobRequest` shape in [start-job.json](examples/start-job.json). Because Menagerie enforces cross-origin protection on state-changing requests, include `Origin` and `Sec-Fetch-Site: same-origin` headers matching `$MENAGERIE_URL`:

```sh
curl -fsS -i -X POST "$MENAGERIE_URL/api/jobs" \
  -H "Cookie: $MENAGERIE_COOKIE" \
  -H "Content-Type: application/json" \
  -H "Origin: $MENAGERIE_URL" \
  -H "Sec-Fetch-Site: same-origin" \
  -d "{\"operation\":\"start\",\"workspace\":\"$MENAGERIE_WORKSPACE\"}"
```

Menagerie acquires the workspace's job slot immediately and answers `202 Accepted` with a `Location: /api/jobs/<job-id>` header and the initial `Job` object:

```json
{
  "jobId": "job-1",
  "host": "build-host",
  "workspace": "sample-space",
  "operation": "start",
  "state": "running",
  "phase": "read-definition",
  "createdAt": "2026-12-22T00:00:00Z",
  "finishedAt": null,
  "lastEventId": 0,
  "error": null,
  "deadline": null,
  "limit": null
}
```

## 5. Stream job events to completion

Now we follow the Server-Sent Events stream at `GET /api/jobs/<job-id>/events` (replace `<job-id>` with the `jobId` returned in Step 4):

```sh
curl -fsS -N \
  -H "Cookie: $MENAGERIE_COOKIE" \
  -H "Accept: text/event-stream" \
  "$MENAGERIE_URL/api/jobs/<job-id>/events"
```

Menagerie emits numbered `state` and `log` events, ending with a terminal `result` event after which the stream closes:

```text
id: 1
event: state
data: {"state":"running","phase":"up","deadline":null,"limit":null}

id: 2
event: log
data: {"text":"starting container"}

id: 3
event: result
data: {"state":"succeeded","error":null}
```

You can run Steps 3 through 5 in one command with the downloadable [api-client.mjs](examples/api-client.mjs) script:

```sh
MENAGERIE_URL="$MENAGERIE_URL" MENAGERIE_COOKIE="$MENAGERIE_COOKIE" MENAGERIE_WORKSPACE="$MENAGERIE_WORKSPACE" node api-client.mjs
```

```text
Listed 3 workspaces.
Started job job-1 (start on sample-space).
Result: succeeded
```

## What we built and next steps

We downloaded the published Workspace API OpenAPI definition, authenticated with a manager session cookie, listed workspaces, started a `start` job on our chosen workspace, and streamed its SSE events to a `succeeded` result.

From here:

- Explore all endpoints, interview answer round-trips, and error kinds in the [Workspace HTTP API reference](reference/workspace-api.md).
- Trigger workspace commits from inside devcontainers with [Commit a workspace over its Unix socket](automate-workspace-commits.md).
- Add provisioning support to workspace templates in [Declare provisioning in a workspace template](author-provisioned-templates.md).
