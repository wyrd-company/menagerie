---
title: Call the Workspace API
order: 20
product: menagerie
---

In this tutorial, we download Menagerie's published OpenAPI definition, authenticate an HTTP client with a manager session cookie, list workspaces, start a workspace job, and stream its Server-Sent Events until the job completes.

For the authentication model and job lifecycle rules behind these endpoints, read [How the Workspace API and jobs work](api-model.md). For every endpoint and schema, see the [Workspace HTTP API reference](reference/workspace-api.md).

## Prerequisites

- A running Menagerie instance (for example at `http://127.0.0.1:8080` or `https://menagerie.example.test`) or the local fixture server (`node web/test/fixture-server/main.ts`).
- Node.js 26 or `curl`.
- An existing workspace folder (for example `sample-alpha`).

## 1. Download the OpenAPI definition and sample payloads

First, download the generated OpenAPI specification and valid sample payloads published alongside these pages:

- OpenAPI 3.1 definition: [workspace-api.openapi.yaml](reference/workspace-api.openapi.yaml)
- Sample job request: [start-job.json](examples/start-job.json)
- Sample backup repository registration check: [register-backup-repository.json](examples/register-backup-repository.json)
- Complete runnable client script: [api-client.mjs](examples/api-client.mjs)

## 2. Obtain a manager session cookie

Every `/api/` route requires a manager session cookie obtained by signing in through `/auth/login` as a member of `menagerie_managers`. Over HTTPS the cookie is named `__Host-menagerie-session`; over local HTTP it is named `menagerie-session`.

Export your Menagerie base URL and session cookie (replace `<menagerie-origin>` with your instance origin and `<session-id>` with the cookie value from your signed-in browser session):

```sh
export MENAGERIE_URL="<menagerie-origin>"
export MENAGERIE_COOKIE="menagerie-session=<session-id>"
```

When developing against the local fixture server (`http://127.0.0.1:8080`), the fixture starts signed in so `MENAGERIE_COOKIE` can be left empty.

## 3. List workspaces

Now we call `GET /api/workspaces` to verify our session and inspect available workspaces:

```sh
curl -fsS -H "Cookie: $MENAGERIE_COOKIE" "$MENAGERIE_URL/api/workspaces"
```

Notice the JSON envelope containing the `workspaces` array, with each workspace's `name`, `state`, `template`, `backupRepository`, `policies`, and `activeJob`:

```json
{
  "workspaces": [
    {
      "name": "sample-alpha",
      "state": "running",
      "containerId": "...",
      "activeJob": null,
      "policies": ["workspace"],
      "needsChoice": [],
      "selectionRevision": 1,
      "appliedRevision": 1,
      "applyFailure": null,
      "selectionImported": true,
      "xolotlKey": null,
      "template": { "id": "sample-kit", "name": "Sample kit" },
      "backupRepository": { "id": "example-backups", "name": "Example backups", "url": "https://git.example.test/example-org/backups.git" },
      "appliedVersion": "1.0.0",
      "appliedCommit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "needsUpgrade": false
    }
  ]
}
```

## 4. Start a workspace job

Now we submit `POST /api/jobs` using the shape in [start-job.json](examples/start-job.json). Because Menagerie enforces cross-origin protection on state-changing requests, include `Origin` and `Sec-Fetch-Site: same-origin` headers matching `$MENAGERIE_URL`:

```sh
curl -fsS -i -X POST "$MENAGERIE_URL/api/jobs" \
  -H "Cookie: $MENAGERIE_COOKIE" \
  -H "Content-Type: application/json" \
  -H "Origin: $MENAGERIE_URL" \
  -H "Sec-Fetch-Site: same-origin" \
  -d '{"operation":"start","workspace":"sample-alpha"}'
```

Menagerie acquires the workspace's job slot immediately and answers `202 Accepted` with a `Location: /api/jobs/<job-id>` header and the initial `Job` object:

```json
{
  "jobId": "job-1",
  "workspace": "sample-alpha",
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

Now we follow the Server-Sent Events stream at `GET /api/jobs/<job-id>/events` (replace `<job-id>` with the `jobId` from Step 4):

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

You can run the entire flow in one command with the downloadable [api-client.mjs](examples/api-client.mjs) script:

```sh
MENAGERIE_URL="$MENAGERIE_URL" MENAGERIE_COOKIE="$MENAGERIE_COOKIE" MENAGERIE_WORKSPACE="sample-alpha" node api-client.mjs
```

```text
Listed 3 workspaces.
Started job job-1 (start on sample-alpha).
Result: succeeded
```

## What we built and next steps

We downloaded the published Workspace API OpenAPI definition, authenticated with a manager session, listed workspaces, started a `start` job, and streamed its SSE events to a `succeeded` result.

From here:

- Explore all endpoints, interview answer round-trips, and error kinds in the [Workspace HTTP API reference](reference/workspace-api.md).
- Trigger workspace commits from inside devcontainers with [Commit a workspace over its Unix socket](automate-workspace-commits.md).
- Add provisioning support to workspace templates in [Declare provisioning in a workspace template](author-provisioned-templates.md).
