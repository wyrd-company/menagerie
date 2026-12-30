// @vitest-environment node
//
// Holds the test-only fixture server, and the requests the UI client sends,
// to the workspace service's published contract
// (docs/specifications/workspace-api.openapi.yaml). A fixture that
// drifts from the real service fails here, not in the browser.
import { readFileSync } from "node:fs";
import { mkdtempSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Ajv2020 } from "ajv/dist/2020.js";
import addFormats from "ajv-formats";
import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { parse } from "yaml";
import {
  answerJob,
  parseInterviewReply,
  registerBackupRepository,
  setBackupRepositoryCredential,
  startJob,
} from "../../src/api/client.ts";
import { createFixture } from "../fixture-server/server.ts";

const specPath = new URL(
  "../../../docs/specifications/workspace-api.openapi.yaml",
  import.meta.url,
);
const spec = parse(readFileSync(specPath, "utf8")) as {
  paths: Record<string, Record<string, { responses: Record<string, unknown> }>>;
};

const ajv = new Ajv2020({ strict: false, allErrors: true });
addFormats.default(ajv);
ajv.addSchema(spec as object, "openapi");

const pointer = (...parts: string[]) =>
  "openapi#/" + parts.map((p) => p.replace(/~/g, "~0").replace(/\//g, "~1")).join("/");

function expectValid(ref: string, value: unknown) {
  const validate = ajv.getSchema(ref) ?? ajv.compile({ $ref: ref });
  const ok = validate(value);
  expect(ok, `${ref}\n${JSON.stringify(validate.errors, null, 2)}\n${JSON.stringify(value)}`).toBe(
    true,
  );
}

/** Validates a response against the operation that declares its status. */
async function expectResponse(path: string, method: string, response: Response): Promise<unknown> {
  const status = String(response.status);
  const operation = spec.paths[path]?.[method];
  expect(operation, `${method} ${path} is not in the contract`).toBeDefined();
  expect(
    Object.keys(operation!.responses),
    `${method} ${path} does not declare ${status}`,
  ).toContain(status);
  if (status === "204") {
    expect(await response.text()).toBe("");
    return;
  }
  const body = (await response.json()) as unknown;
  const declared = operation!.responses[status] as { $ref?: string };
  const ref = declared.$ref
    ? pointer("components", "schemas", "ErrorEnvelope")
    : pointer("paths", path, method, "responses", status, "content", "application/json", "schema");
  expectValid(ref, body);
  return body;
}

const schema = (name: string) => pointer("components", "schemas", name);

let base = "";
const fixture = createFixture({ distDir: mkdtempSync(join(tmpdir(), "contract-dist-")) });

beforeAll(async () => {
  await new Promise<void>((resolve) => fixture.server.listen(0, "127.0.0.1", resolve));
  base = `http://127.0.0.1:${(fixture.server.address() as AddressInfo).port}`;
});
afterAll(() => fixture.close());

const call = (path: string, init?: RequestInit) => fetch(base + path, init);
const post = (path: string, body: unknown) =>
  call(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });

/** Reads a job's event stream until `done` holds or the stream ends. */
async function readEvents(jobId: string, done: (types: string[]) => boolean) {
  const controller = new AbortController();
  const response = await call(`/api/jobs/${jobId}/events`, { signal: controller.signal });
  expect(response.headers.get("content-type")).toContain("text/event-stream");
  const reader = response.body!.pipeThrough(new TextDecoderStream()).getReader();
  const events: { id: string; type: string; data: string }[] = [];
  let buffer = "";
  while (!done(events.map((e) => e.type))) {
    const { value, done: ended } = await reader.read();
    if (ended) break;
    buffer += value;
    let end: number;
    while ((end = buffer.indexOf("\n\n")) >= 0) {
      const block = buffer.slice(0, end);
      buffer = buffer.slice(end + 2);
      const lines = block.split("\n");
      const field = (name: string) =>
        lines.filter((l) => l.startsWith(`${name}: `)).map((l) => l.slice(name.length + 2));
      if (field("event").length === 0) continue; // a retry line
      events.push({
        id: field("id")[0]!,
        type: field("event")[0]!,
        data: field("data").join("\n"),
      });
    }
  }
  controller.abort();
  return events;
}

function expectEvents(events: { type: string; data: string }[]) {
  const names: Record<string, string> = {
    state: "StateEvent",
    log: "LogEvent",
    interview: "InterviewReply",
    result: "ResultEvent",
  };
  for (const event of events) {
    expect(Object.keys(names), `undeclared event type ${event.type}`).toContain(event.type);
    expect(event.data.includes("\n"), `${event.type} data spans lines`).toBe(false);
    expectValid(schema(names[event.type]!), JSON.parse(event.data));
  }
}

describe("the fixture server keeps the workspace API contract", () => {
  it("answers its version", async () => {
    await expectResponse("/api/version", "get", await call("/api/version"));
  });

  it("changes a workspace's answers and refuses one whose version is unknown", async () => {
    await post("/__fixture/reset", {});
    const started = await post("/api/jobs", {
      operation: "change-answers",
      workspace: "sample-alpha",
    });
    expect(started.status).toBe(202);
    await expectResponse("/api/jobs", "post", started);
    await post("/__fixture/applied", { workspace: "sample-beta", version: null });
    const refused = await post("/api/jobs", {
      operation: "change-answers",
      workspace: "sample-beta",
    });
    expect(refused.status).toBe(409);
    await expectResponse("/api/jobs", "post", refused);
  });

  it("mints a T3 Code pairing token and refuses a stopped workspace", async () => {
    await post("/__fixture/reset", {});
    const path = "/api/workspaces/{name}/t3-code-pairing-tokens";
    const minted = await call("/api/workspaces/sample-alpha/t3-code-pairing-tokens", {
      method: "POST",
    });
    expect(minted.status).toBe(201);
    await expectResponse(path, "post", minted);
    const refused = await call("/api/workspaces/sample-beta/t3-code-pairing-tokens", {
      method: "POST",
    });
    expect(refused.status).toBe(409);
    await expectResponse(path, "post", refused);
  });

  it("reads policies and saves revisioned required policies and groups", async () => {
    await post("/__fixture/reset", {});
    await expectResponse("/api/policies", "get", await call("/api/policies"));
    const response = await call("/api/policies/settings", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        required: ["workspace"],
        groups: [{ name: "Operator SSH", mode: "multi", policies: ["bob-ssh", "ira-ssh"] }],
        revision: 0,
      }),
    });
    const settings = await expectResponse("/api/policies/settings", "put", response);
    expect(settings).toMatchObject({ revision: 1, groups: [{ id: 1 }] });
    await expectResponse("/api/workspaces", "get", await call("/api/workspaces"));
    const stale = await call("/api/policies/settings", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ required: [], groups: [], revision: 0 }),
    });
    expect(await expectResponse("/api/policies/settings", "put", stale)).toMatchObject({
      error: { kind: "settings-changed" },
    });
  });

  it("lists workspaces, templates and jobs", async () => {
    await post("/__fixture/reset", {});
    await expectResponse("/api/workspaces", "get", await call("/api/workspaces"));
    await expectResponse("/api/templates", "get", await call("/api/templates"));
    await expectResponse("/api/backup-repositories", "get", await call("/api/backup-repositories"));
    await expectResponse("/api/jobs", "get", await call("/api/jobs"));
  });

  it("registers and removes backup repositories, and creates to a chosen one", async () => {
    await post("/__fixture/reset", {});
    const url = "git@git.example.test:client-org/backups.git";
    const offered = await expectResponse("/api/credentials", "get", await call("/api/credentials"));
    const key = (offered as { sshKeys: { publicKey: string }[] }).sshKeys[0]!.publicKey;
    const credential = { sshKey: key };
    const checked = await post("/api/backup-repositories", {
      name: "Client backups",
      url,
      credential,
      check: true,
    });
    expect(await expectResponse("/api/backup-repositories", "post", checked)).toMatchObject({
      id: "client-backups",
      credential: { sshKey: key },
      workspaces: [],
    });
    const registered = await post("/api/backup-repositories", {
      name: "Client backups",
      url,
      credential,
    });
    expect(registered.headers.get("location")).toBe("/api/backup-repositories/client-backups");
    await expectResponse("/api/backup-repositories", "post", registered);
    for (const [refused, kind, check] of [
      [{ name: "Again", url, credential }, "backup-repository-exists", undefined],
      [{ name: "Local", url: "/srv/backups.git" }, "backup-repository-check-failed", "url"],
      [
        { name: "No key", url: "git@git.example.test:o/other.git" },
        "backup-repository-check-failed",
        "credential",
      ],
      [
        { name: "Read only", url: "git@git.example.test:o/readonly.git", credential },
        "backup-repository-check-failed",
        "write",
      ],
    ] as const) {
      const body = await expectResponse(
        "/api/backup-repositories",
        "post",
        await post("/api/backup-repositories", refused),
      );
      expect(body).toMatchObject({ error: { kind, ...(check ? { check } : {}) } });
    }
    const two = await expectResponse(
      "/api/jobs",
      "post",
      await post("/api/jobs", {
        operation: "create",
        workspace: "fresh",
        templateId: "sample-kit",
      }),
    );
    expect(two).toMatchObject({ error: { kind: "invalid-request" } });
    const started = await post("/api/jobs", {
      operation: "create",
      workspace: "fresh",
      templateId: "sample-kit",
      backupRepositoryId: "client-backups",
    });
    expect(started.status).toBe(202);
    for (const [body, kind] of [
      [{ backupRepositoryId: "example-backups" }, "backup-repository-unchanged"],
      [{ backupRepositoryId: "absent" }, "unknown-backup-repository"],
      [{}, "invalid-request"],
    ] as const) {
      const refused = await expectResponse(
        "/api/jobs",
        "post",
        await post("/api/jobs", { operation: "move-backup", workspace: "sample-alpha", ...body }),
      );
      expect(refused).toMatchObject({ error: { kind } });
    }
    const moving = await post("/api/jobs", {
      operation: "move-backup",
      workspace: "sample-alpha",
      backupRepositoryId: "client-backups",
    });
    expect(moving.status).toBe(202);
    const put = (path: string, body: unknown) =>
      call(path, { method: "PUT", body: JSON.stringify(body) });
    const changePath = "/api/backup-repositories/{id}/credential";
    const changed = await put("/api/backup-repositories/example-backups/credential", {
      credential,
      check: true,
    });
    expect(await expectResponse(changePath, "put", changed)).toMatchObject({
      credential: { sshKey: key },
    });
    for (const [path, body, kind] of [
      [
        "example-backups",
        { credential: { githubApp: "example-org" } },
        "backup-repository-check-failed",
      ],
      ["absent", { credential }, "unknown-backup-repository"],
      ["example-backups", {}, "invalid-request"],
    ] as const) {
      const refused = await expectResponse(
        changePath,
        "put",
        await put(`/api/backup-repositories/${path}/credential`, body),
      );
      expect(refused).toMatchObject({ error: { kind } });
    }
    const inUse = await call("/api/backup-repositories/example-backups", { method: "DELETE" });
    expect(await expectResponse("/api/backup-repositories/{id}", "delete", inUse)).toMatchObject({
      error: { kind: "backup-repository-in-use" },
    });
    await post("/__fixture/reset", {});
    await post("/api/backup-repositories", { name: "Spare", url, credential });
    const removed = await call("/api/backup-repositories/spare", { method: "DELETE" });
    expect(removed.status).toBe(204);
    const missing = await call("/api/backup-repositories/spare", { method: "DELETE" });
    expect(await expectResponse("/api/backup-repositories/{id}", "delete", missing)).toMatchObject({
      error: { kind: "unknown-backup-repository" },
    });
  });

  it("registers, upgrades, edits and removes templates", async () => {
    await post("/__fixture/reset", {});
    const credential = { githubApp: "example-org" };
    expect(
      await expectResponse(
        "/api/templates/addresses",
        "post",
        await post("/api/templates/addresses", {
          address: "https://git.example.test/example-org/sample-tools@1.0.0",
        }),
      ),
    ).toEqual({ url: "https://git.example.test/example-org/sample-tools" });
    expect(
      await expectResponse(
        "/api/templates/addresses",
        "post",
        await post("/api/templates/addresses", { address: "/srv/templates/kit" }),
      ),
    ).toMatchObject({ error: { kind: "template-check-failed", check: "address" } });
    const registered = await post("/api/templates", {
      name: "Sample tools",
      address: "https://git.example.test/example-org/sample-tools@1.0.0",
      runnerImage: "alpine:3.22",
      credential,
    });
    expect(registered.headers.get("location")).toBe("/api/templates/sample-tools");
    expect(await expectResponse("/api/templates", "post", registered)).toMatchObject({
      id: "sample-tools",
      address: "https://git.example.test/example-org/sample-tools",
      currentVersion: "1.0.0",
      credential,
    });
    for (const [address, check, body] of [
      ["/srv/templates/kit", "address", { credential }],
      ["https://git.example.test/example-org/kit", "credential", {}],
      ["https://git.example.test/example-org/bare", "definition", { credential }],
    ] as const) {
      const refused = await expectResponse(
        "/api/templates",
        "post",
        await post("/api/templates", { name: "Kit", address, ...body }),
      );
      expect(refused).toMatchObject({ error: { kind: "template-check-failed", check } });
    }
    const change = "/api/templates/{id}/credential";
    const put = (path: string, body: unknown) =>
      call(path, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
    const key = { sshKey: "ssh-ed25519 AAAA" };
    expect(
      await expectResponse(
        change,
        "put",
        await put("/api/templates/sample-tools/credential", { credential: key }),
      ),
    ).toMatchObject({ error: { kind: "template-check-failed", check: "credential" } });
    expect(
      await expectResponse(
        change,
        "put",
        await put("/api/templates/sample-tools/credential", { credential, check: true }),
      ),
    ).toMatchObject({ credential });
    expect(
      await expectResponse(
        change,
        "put",
        await put("/api/templates/absent/credential", { credential }),
      ),
    ).toMatchObject({ error: { kind: "unknown-template" } });
    expect(
      await expectResponse(
        "/api/templates",
        "post",
        await post("/api/templates", {
          name: "Again",
          address: "https://git.example.test/example-org/sample-tools",
          credential,
        }),
      ),
    ).toMatchObject({ error: { kind: "template-exists" } });
    const path = "/api/templates/{id}/upgrades";
    const checks = "/api/templates/{id}/version-checks";
    expect(
      await expectResponse(
        path,
        "post",
        await post("/api/templates/sample-tools/upgrades", { version: "1.0.0" }),
      ),
    ).toMatchObject({ error: { kind: "version-not-newer" } });
    // A version tagged later is a found version once a check finds it.
    await post("/__fixture/release-version", { template: "sample-tools", version: "1.1.0" });
    expect(
      await expectResponse(
        path,
        "post",
        await post("/api/templates/sample-tools/upgrades", { version: "1.1.0" }),
      ),
    ).toMatchObject({ error: { kind: "version-not-newer" } });
    expect(
      await expectResponse(
        checks,
        "post",
        await post("/api/templates/sample-tools/version-checks", {}),
      ),
    ).toMatchObject({ newestVersion: "1.1.0", currentMoved: false, lastCheck: { failure: null } });
    expect(
      await expectResponse(
        path,
        "post",
        await post("/api/templates/sample-tools/upgrades", { version: "1.1.0" }),
      ),
    ).toMatchObject({ currentVersion: "1.1.0" });
    // A check while the template service is down answers 200 with the failure.
    await post("/__fixture/template-service", { available: false });
    expect(
      await expectResponse(
        checks,
        "post",
        await post("/api/templates/sample-tools/version-checks", {}),
      ),
    ).toMatchObject({
      newestVersion: "1.1.0",
      lastCheck: { failure: "template-service-unavailable" },
    });
    await post("/__fixture/template-service", { available: true });
    expect(
      await expectResponse(checks, "post", await post("/api/templates/absent/version-checks", {})),
    ).toMatchObject({ error: { kind: "unknown-template" } });
    // A moved tag refuses creates and upgrades until the template takes it again.
    await post("/__fixture/move-tag", { template: "sample-kit" });
    expect(
      await expectResponse(
        checks,
        "post",
        await post("/api/templates/sample-kit/version-checks", {}),
      ),
    ).toMatchObject({ currentMoved: true });
    await post("/__fixture/applied", { workspace: "sample-beta", version: "1.0.0" });
    for (const request of [
      { operation: "create", workspace: "sample-new", templateId: "sample-kit" },
      { operation: "upgrade", workspace: "sample-beta" },
    ])
      expect(
        await expectResponse("/api/jobs", "post", await post("/api/jobs", request)),
      ).toMatchObject({
        error: { kind: "template-version-moved" },
      });
    expect(
      await expectResponse(
        path,
        "post",
        await post("/api/templates/sample-kit/upgrades", { version: "1.1.0" }),
      ),
    ).toMatchObject({ currentVersion: "1.1.0", currentMoved: false });
    const edited = await call("/api/templates/sample-tools", {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: "Tools", runnerImage: null }),
    });
    expect(await expectResponse("/api/templates/{id}", "patch", edited)).toMatchObject({
      name: "Tools",
      runnerImage: null,
    });
    const inUse = await call("/api/templates/sample-kit", { method: "DELETE" });
    expect(await expectResponse("/api/templates/{id}", "delete", inUse)).toMatchObject({
      error: { kind: "template-in-use" },
    });
    const removed = await call("/api/templates/sample-tools", { method: "DELETE" });
    expect(removed.status).toBe(204);
    expect(Object.keys(spec.paths["/api/templates/{id}"]!.delete!.responses)).toContain("204");
    const missing = await call("/api/templates/sample-tools", { method: "DELETE" });
    expect(await expectResponse("/api/templates/{id}", "delete", missing)).toMatchObject({
      error: { kind: "unknown-template" },
    });
    expect(
      await expectResponse(
        "/api/jobs",
        "post",
        await post("/api/jobs", {
          operation: "upgrade",
          workspace: "sample-alpha",
          templateId: "x",
        }),
      ),
    ).toMatchObject({ error: { kind: "invalid-request" } });
  });

  it("starts a container job, streams it and refuses a second job for the workspace", async () => {
    await post("/__fixture/reset", {});
    const started = await post("/api/jobs", { operation: "rebuild", workspace: "sample-slow" });
    expect(started.headers.get("location")).toMatch(/^\/api\/jobs\/.+/);
    const job = (await expectResponse("/api/jobs", "post", started)) as { jobId: string };
    const busy = await expectResponse(
      "/api/jobs",
      "post",
      await post("/api/jobs", { operation: "stop", workspace: "sample-slow" }),
    );
    expect(busy).toMatchObject({ error: { kind: "workspace-busy", activeJobId: job.jobId } });
    await expectResponse("/api/jobs/{id}", "get", await call(`/api/jobs/${job.jobId}`));
    await post(`/__fixture/release/${job.jobId}`, {});
    expectEvents(await readEvents(job.jobId, (types) => types.includes("result")));
  });

  it("answers a failing job's result with an error kind the contract names", async () => {
    await post("/__fixture/reset", {});
    const job = (await (
      await post("/api/jobs", { operation: "start", workspace: "sample-broken" })
    ).json()) as { jobId: string };
    const events = await readEvents(job.jobId, (types) => types.includes("result"));
    expectEvents(events);
    expect(JSON.parse(events.at(-1)!.data)).toMatchObject({
      state: "failed",
      error: { kind: "initialize-command-failed" },
    });
  });

  it("refuses unknown jobs, workspaces, templates and malformed requests with error envelopes", async () => {
    await post("/__fixture/reset", {});
    const kinds = [
      [
        await expectResponse("/api/jobs/{id}", "get", await call("/api/jobs/missing")),
        "job-not-found",
      ],
      [
        await expectResponse(
          "/api/jobs",
          "post",
          await post("/api/jobs", { operation: "start", workspace: "sample-missing" }),
        ),
        "workspace-not-found",
      ],
      [
        await expectResponse(
          "/api/jobs",
          "post",
          await post("/api/jobs", {
            operation: "create",
            workspace: "sample-new",
            templateId: "nope",
          }),
        ),
        "unknown-template",
      ],
      [
        await expectResponse(
          "/api/jobs",
          "post",
          await post("/api/jobs", {
            operation: "create",
            workspace: "sample-alpha",
            templateId: "sample-kit",
          }),
        ),
        "workspace-exists",
      ],
      [
        await expectResponse(
          "/api/jobs",
          "post",
          await post("/api/jobs", { workspace: "sample-alpha" }),
        ),
        "invalid-request",
      ],
    ] as const;
    for (const [body, kind] of kinds) expect(body).toMatchObject({ error: { kind } });
  });

  it("runs a create interview: replies, rejection, mismatch, completion and result", async () => {
    await post("/__fixture/reset", {});
    const job = (await (
      await post("/api/jobs", {
        operation: "create",
        workspace: "sample-space",
        templateId: "sample-kit",
      })
    ).json()) as { jobId: string };
    const first = await readEvents(job.jobId, (types) => types.includes("interview"));
    expectEvents(first);
    const reply = parseInterviewReply(first.find((e) => e.type === "interview")!.data);
    const template = reply.document?.context.template ?? "";
    const answer = (session: string, answers: object) =>
      call(`/api/jobs/${job.jobId}/answers`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: `{"session":${session},"submission":${JSON.stringify({ template, answers })}}`,
      });
    // Each reply is read as text so the next answer carries its session as received.
    const reply200 = async (response: Response) => {
      const text = await response.clone().text();
      await expectResponse("/api/jobs/{id}/answers", "post", response);
      return parseInterviewReply(text);
    };
    const mismatch = await expectResponse(
      "/api/jobs/{id}/answers",
      "post",
      await answer('{"other":1}', {}),
    );
    expect(mismatch).toMatchObject({ error: { kind: "session-mismatch" } });
    const rejected = await reply200(await answer(reply.session, { labels: ["Bad Label"] }));
    expect(rejected.document).toMatchObject({
      status: "questions",
      errors: { labels: expect.any(Array) },
    });
    const second = await reply200(await answer(rejected.session, { title: "Sample project" }));
    expect(second.state).toBe("questions");
    const done = await reply200(await answer(second.session, {}));
    expect(done).toMatchObject({ state: "completed", document: null });
    const notWaiting = await expectResponse(
      "/api/jobs/{id}/answers",
      "post",
      await answer(done.session, {}),
    );
    expect(notWaiting).toMatchObject({ error: { kind: "job-not-waiting" } });
    const all = await readEvents(job.jobId, (types) => types.includes("result"));
    expectEvents(all);
    expect(JSON.parse(all.at(-1)!.data)).toMatchObject({
      state: "succeeded",
      apply: { outcome: "written" },
    });
  });

  it("cancels a waiting create and makes the name available", async () => {
    await post("/__fixture/reset", {});
    const input = { operation: "create", workspace: "sample-space", templateId: "sample-kit" };
    const job = (await (await post("/api/jobs", input)).json()) as { jobId: string };
    await readEvents(job.jobId, (types) => types.includes("interview"));
    const path = "/api/jobs/{id}/cancel";
    const cancel = (id: string) => call(`/api/jobs/${id}/cancel`, { method: "POST" });
    const cancelled = await cancel(job.jobId);
    expect(cancelled.status).toBe(204);
    await expectResponse(path, "post", cancelled);
    const all = await readEvents(job.jobId, (types) => types.includes("result"));
    expectEvents(all);
    expect(JSON.parse(all.at(-1)!.data)).toEqual({ state: "ended", error: null });
    expect(await expectResponse(path, "post", await cancel(job.jobId))).toMatchObject({
      error: { kind: "job-not-waiting" },
    });
    expect(await expectResponse(path, "post", await cancel("missing"))).toMatchObject({
      error: { kind: "job-not-found" },
    });
    expect((await post("/api/jobs", input)).status).toBe(202);
  });

  it("answers a conflicted upgrade with the contract's result and apply", async () => {
    await post("/__fixture/reset", {});
    await post("/__fixture/options", { upgradeDocument: "uncovered" });
    const job = (await (
      await post("/api/jobs", {
        operation: "upgrade",
        workspace: "sample-beta",
      })
    ).json()) as { jobId: string };
    const events = await readEvents(job.jobId, (types) => types.includes("interview"));
    const reply = parseInterviewReply(events.find((e) => e.type === "interview")!.data);
    expect(
      await expectResponse(
        "/api/jobs/{id}/cancel",
        "post",
        await call(`/api/jobs/${job.jobId}/cancel`, { method: "POST" }),
      ),
    ).toMatchObject({ error: { kind: "job-not-waiting" } });
    await call(`/api/jobs/${job.jobId}/answers`, {
      method: "POST",
      body: `{"session":${reply.session},"submission":${JSON.stringify({ template: reply.document?.context.template, answers: { region: "north" } })}}`,
    });
    const all = await readEvents(job.jobId, (types) => types.includes("result"));
    expectEvents(all);
    expect(JSON.parse(all.at(-1)!.data)).toMatchObject({
      state: "failed",
      error: { kind: "merge-conflicted" },
      apply: { outcome: "conflicted" },
    });
  });

  it("answers a signed-out API request with 401 unauthenticated", async () => {
    await post("/__fixture/reset", {});
    await post("/__fixture/auth", { signedIn: false });
    const body = await (await call("/api/workspaces")).json();
    expectValid(schema("ErrorEnvelope"), body);
    expect(body).toMatchObject({ error: { kind: "unauthenticated" } });
    await post("/__fixture/auth", { signedIn: true });
  });
});

describe("the UI client sends request bodies the contract accepts", () => {
  it("starts every operation with a JobRequest", async () => {
    const bodies: unknown[] = [];
    vi.stubGlobal("fetch", async (_: string, init: RequestInit) => {
      bodies.push(JSON.parse(init.body as string));
      return Response.json({}, { status: 202 });
    });
    try {
      for (const operation of ["start", "stop", "rebuild"] as const)
        await startJob({ operation, workspace: "sample" });
      await startJob({ operation: "create", workspace: "sample", templateId: "sample-kit" });
      await startJob({
        operation: "create",
        workspace: "sample",
        templateId: "sample-kit",
        backupRepositoryId: "example-backups",
      });
      await startJob({
        operation: "move-backup",
        workspace: "sample",
        backupRepositoryId: "client-backups",
      });
      await startJob({ operation: "upgrade", workspace: "sample" });
    } finally {
      vi.unstubAllGlobals();
    }
    for (const body of bodies) expectValid(schema("JobRequest"), body);
    expect(bodies).toHaveLength(7);
  });

  it("registers a backup repository and changes its credential with bodies the contract accepts", async () => {
    const bodies: unknown[] = [];
    vi.stubGlobal("fetch", async (_: string, init: RequestInit) => {
      bodies.push(JSON.parse(init.body as string));
      return Response.json({}, { status: 200 });
    });
    try {
      await registerBackupRepository({
        name: "Sample",
        url: "git@git.example.test:o/r.git",
        credential: { sshKey: "ssh-ed25519 AAAA" },
        check: true,
      });
      await registerBackupRepository({
        name: "Sample",
        url: "https://elsewhere.example.test/o/r.git",
      });
      await setBackupRepositoryCredential("sample", { githubApp: "example-org" }, true);
      await setBackupRepositoryCredential("sample", { sshKey: "ssh-ed25519 AAAA" });
    } finally {
      vi.unstubAllGlobals();
    }
    expectValid(schema("BackupRepositoryRegistration"), bodies[0]);
    expectValid(schema("BackupRepositoryRegistration"), bodies[1]);
    const change = pointer(
      "paths",
      "/api/backup-repositories/{id}/credential",
      "put",
      "requestBody",
      "content",
      "application/json",
      "schema",
    );
    expectValid(change, bodies[2]);
    expectValid(change, bodies[3]);
  });

  it("answers with an AnswerRequest that carries the session as received", async () => {
    let sent = "";
    vi.stubGlobal("fetch", async (_: string, init: RequestInit) => {
      sent = init.body as string;
      return new Response("", { status: 200 });
    });
    const session = '{"counter":12345678901234567890,"ratio":1.0}';
    try {
      await answerJob(
        "job-1",
        parseInterviewReply(
          `{"session":${session},"state":"questions","document":null,"warnings":[]}`,
        ).session,
        {
          template: "sample",
          answers: { title: "Sample" },
        },
      );
    } finally {
      vi.unstubAllGlobals();
    }
    expectValid(schema("AnswerRequest"), JSON.parse(sent));
    expect(sent).toBe(
      `{"session":${session},"submission":{"template":"sample","answers":{"title":"Sample"}}}`,
    );
  });
});
