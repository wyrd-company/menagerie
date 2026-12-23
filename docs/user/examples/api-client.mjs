#!/usr/bin/env node
// Minimal Workspace API client for the Developers tutorial.
// Lists workspaces, starts a job for one workspace, and streams its Server-Sent
// Events until the terminal result event arrives.
//
// Usage:
//   MENAGERIE_URL=https://menagerie.example.test \
//   MENAGERIE_COOKIE='__Host-menagerie-session=<session-id>' \
//   MENAGERIE_WORKSPACE=sample-space \
//   node api-client.mjs
import { fileURLToPath } from "node:url";

export async function runExample({ baseUrl, cookie, workspace, operation = "start" }) {
  const origin = new URL(baseUrl).origin;
  const authHeaders = cookie ? { Cookie: cookie } : {};

  // 1. List workspaces.
  const listRes = await fetch(`${origin}/api/workspaces`, { headers: authHeaders });
  if (!listRes.ok) {
    throw new Error(`GET /api/workspaces failed (${listRes.status}): ${await listRes.text()}`);
  }
  const { workspaces } = await listRes.json();

  // 2. Start a job (include Origin and Sec-Fetch-Site for cross-origin protection).
  const startRes = await fetch(`${origin}/api/jobs`, {
    method: "POST",
    headers: {
      ...authHeaders,
      "Content-Type": "application/json",
      Origin: origin,
      "Sec-Fetch-Site": "same-origin",
    },
    body: JSON.stringify({ operation, workspace }),
  });
  if (startRes.status !== 202) {
    throw new Error(`POST /api/jobs failed (${startRes.status}): ${await startRes.text()}`);
  }
  const job = await startRes.json();

  // 3. Stream events until the terminal `result` event arrives.
  const eventsRes = await fetch(`${origin}/api/jobs/${encodeURIComponent(job.jobId)}/events`, {
    headers: { ...authHeaders, Accept: "text/event-stream" },
  });
  if (!eventsRes.ok || !eventsRes.body) {
    throw new Error(`GET /api/jobs/${job.jobId}/events failed (${eventsRes.status})`);
  }

  const events = [];
  const reader = eventsRes.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  while (true) {
    const { value, done } = await reader.read();
    if (done) break;
    buffer += value;
    let boundary;
    while ((boundary = buffer.indexOf("\n\n")) >= 0) {
      const block = buffer.slice(0, boundary);
      buffer = buffer.slice(boundary + 2);
      const lines = block.split("\n");
      const type = lines.find((l) => l.startsWith("event: "))?.slice(7);
      const data = lines.filter((l) => l.startsWith("data: ")).map((l) => l.slice(6)).join("\n");
      if (!type || !data) continue;
      const parsed = JSON.parse(data);
      events.push({ type, data: parsed });
      if (type === "result") {
        await reader.cancel();
        return { workspaces, job, result: parsed, events };
      }
    }
  }
  throw new Error(`job ${job.jobId} stream ended without a result event`);
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  const baseUrl = process.env.MENAGERIE_URL ?? "https://menagerie.example.test";
  const cookie = process.env.MENAGERIE_COOKIE ?? "";
  const workspace = process.env.MENAGERIE_WORKSPACE ?? "sample-space";
  const operation = process.env.MENAGERIE_OPERATION ?? "start";
  const out = await runExample({ baseUrl, cookie, workspace, operation });
  console.log(`Listed ${out.workspaces.length} workspaces.`);
  console.log(`Started job ${out.job.jobId} (${out.job.operation} on ${out.job.workspace}).`);
  console.log(`Result: ${out.result.state}`);
}
