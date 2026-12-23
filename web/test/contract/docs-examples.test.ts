// @vitest-environment node
//
// Proves two documentation guarantees:
//   1. The published developer tutorial script (docs/user/examples/api-client.mjs)
//      runs end-to-end with an authenticated manager session cookie and matching
//      Origin/Sec-Fetch-Site headers (list workspaces, start job, stream SSE
//      events to completion) and fails cleanly when unauthenticated.
//   2. The documentation checker's guards (scripts/docs/check.mjs) fail on
//      specification drift, listed-but-unused assets, removed sole asset links,
//      invalid examples, and links (including Markdown autolinks) into private
//      design documents.
import { cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { createFixture } from "../fixture-server/server.ts";

const repoRoot = fileURLToPath(new URL("../../..", import.meta.url));
const apiClientUrl = pathToFileURL(join(repoRoot, "docs/user/examples/api-client.mjs")).href;
const docsCheckUrl = pathToFileURL(join(repoRoot, "scripts/docs/check.mjs")).href;
const { runExample } = (await import(apiClientUrl)) as {
  runExample: (opts: {
    baseUrl: string;
    cookie?: string;
    workspace: string;
    operation?: string;
  }) => Promise<{
    workspaces: { name: string }[];
    job: { jobId: string; operation: string; workspace: string };
    result: { state: string; error: unknown };
    events: { type: string; data: unknown }[];
  }>;
};
const { checkDocumentation } = (await import(docsCheckUrl)) as {
  checkDocumentation: (root?: string) => {
    failures: { check: string; where: string; message: string }[];
    counts: Record<string, number>;
  };
};

let fixtureBase = "";
let authBase = "";
const requiredCookie = "__Host-menagerie-session=valid-test-session";
const distDir = mkdtempSync(join(tmpdir(), "docs-example-dist-"));
const fixture = createFixture({ distDir });
let authProxy: Server;

beforeAll(async () => {
  await new Promise<void>((resolve) => fixture.server.listen(0, "127.0.0.1", resolve));
  fixtureBase = `http://127.0.0.1:${(fixture.server.address() as AddressInfo).port}`;

  // Fronts the fixture with strict session-cookie and cross-origin checks,
  // mirroring Menagerie's HTTPS auth middleware.
  authProxy = createServer((req, res) => {
    void (async () => {
      const origin = `http://127.0.0.1:${(authProxy.address() as AddressInfo).port}`;
      if (req.headers.cookie !== requiredCookie) {
        res.writeHead(401, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: { kind: "unauthenticated", message: "sign in" } }));
        return;
      }
      if (req.method === "POST") {
        if (req.headers.origin !== origin || req.headers["sec-fetch-site"] !== "same-origin") {
          res.writeHead(403, { "Content-Type": "application/json" });
          res.end(
            JSON.stringify({ error: { kind: "cross-origin-request", message: "cross-origin" } }),
          );
          return;
        }
      }
      const chunks: Buffer[] = [];
      for await (const chunk of req) chunks.push(Buffer.from(chunk as Uint8Array));
      const upstream = await fetch(`${fixtureBase}${req.url}`, {
        method: req.method,
        headers: {
          ...(req.headers["content-type"] ? { "Content-Type": req.headers["content-type"] } : {}),
          ...(req.headers.accept ? { Accept: req.headers.accept } : {}),
        },
        body: req.method === "POST" ? Buffer.concat(chunks) : undefined,
      });
      res.writeHead(upstream.status, {
        "Content-Type": upstream.headers.get("content-type") ?? "application/json",
      });
      if (!upstream.body) {
        res.end();
        return;
      }
      for await (const chunk of upstream.body) res.write(chunk);
      res.end();
    })();
  });
  await new Promise<void>((resolve) => authProxy.listen(0, "127.0.0.1", resolve));
  authBase = `http://127.0.0.1:${(authProxy.address() as AddressInfo).port}`;
});

afterAll(() => {
  authProxy.close();
  fixture.close();
  rmSync(distDir, { recursive: true, force: true });
});

function copyDocsFixture(): string {
  const scratch = mkdtempSync(join(tmpdir(), "menagerie-docs-guard-"));
  for (const rel of [
    "docs/specifications",
    "docs/user",
    "docs/demo",
    "backend/cmd/workspace-commit",
  ]) {
    cpSync(join(repoRoot, rel), join(scratch, rel), { recursive: true });
  }
  mkdirSync(join(scratch, "web/test/contract"), { recursive: true });
  writeFileSync(join(scratch, "web/test/contract/docs-examples.test.ts"), "// marker\n");
  return scratch;
}

describe("published developer example runs against an authenticated endpoint", () => {
  it("lists workspaces, starts a job, and streams SSE events with session cookie and same-origin headers", async () => {
    await fetch(`${fixtureBase}/__fixture/reset`, { method: "POST" });
    // Verify missing cookie fails with 401.
    await expect(
      runExample({ baseUrl: authBase, workspace: "sample-alpha", operation: "start" }),
    ).rejects.toThrow("401");

    const startPayload = JSON.parse(
      readFileSync(join(repoRoot, "docs/user/examples/start-job.json"), "utf8"),
    ) as { operation: string; workspace: string };
    expect(startPayload.workspace).toBe("sample-space");

    // Pick an existing workspace from the authenticated instance and run the sample operation.
    const out = await runExample({
      baseUrl: authBase,
      cookie: requiredCookie,
      workspace: "sample-alpha",
      operation: startPayload.operation,
    });
    expect(out.workspaces.some((w) => w.name === "sample-alpha")).toBe(true);
    expect(out.job.operation).toBe("start");
    expect(out.job.workspace).toBe("sample-alpha");
    expect(out.result).toEqual({ state: "succeeded", error: null });
    expect(out.events.at(-1)?.type).toBe("result");
  });
});

describe("documentation checker guards catch real regressions", () => {
  it("fails when a canonical specification changes without regenerating reference", () => {
    const scratch = copyDocsFixture();
    try {
      const schemaPath = join(scratch, "docs/specifications/provisioning-declaration.schema.json");
      const schema = JSON.parse(readFileSync(schemaPath, "utf8")) as { description: string };
      schema.description += " Mutated without regeneration.";
      writeFileSync(schemaPath, JSON.stringify(schema, null, 2) + "\n");

      const { failures } = checkDocumentation(scratch);
      expect(
        failures.some(
          (f) => f.check === "reference" && f.where.includes("provisioning-declaration"),
        ),
      ).toBe(true);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  });

  it("fails when a listed asset is unused by any page or product field", () => {
    const scratch = copyDocsFixture();
    try {
      writeFileSync(join(scratch, "docs/user/assets/unused.txt"), "unused\n");
      const docsYmlPath = join(scratch, "docs/user/docs.yml");
      const docsYml = readFileSync(docsYmlPath, "utf8").replace(
        "  - assets/social-image.png\n",
        "  - assets/social-image.png\n  - assets/unused.txt\n",
      );
      writeFileSync(docsYmlPath, docsYml);

      const { failures } = checkDocumentation(scratch);
      expect(
        failures.some((f) => f.check === "assets" && f.message.includes("assets/unused.txt")),
      ).toBe(true);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  });

  it("fails when an asset loses its sole owning-page link and no product field names it", () => {
    const scratch = copyDocsFixture();
    try {
      const pagePath = join(scratch, "docs/user/api-quickstart.md");
      const stripped = readFileSync(pagePath, "utf8").replaceAll(
        "(examples/api-client.mjs)",
        "(reference/workspace-api.md)",
      );
      writeFileSync(pagePath, stripped);

      const { failures } = checkDocumentation(scratch);
      expect(
        failures.some((f) => f.check === "assets" && f.message.includes("examples/api-client.mjs")),
      ).toBe(true);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  });

  it("fails when a published page links into private design documents via Markdown link or autolink", () => {
    const scratch = copyDocsFixture();
    try {
      const pagePath = join(scratch, "docs/user/overview.md");
      const original = readFileSync(pagePath, "utf8");

      writeFileSync(
        pagePath,
        original +
          "\nSee [spec](https://github.com/wyrd-company/menagerie/blob/main/docs/specifications/configuration.yml).\n",
      );
      expect(
        checkDocumentation(scratch).failures.some(
          (f) => f.check === "links" && f.message.includes("private design document"),
        ),
      ).toBe(true);

      writeFileSync(
        pagePath,
        original +
          "\nSee <https://github.com/wyrd-company/menagerie/blob/main/docs/specifications/configuration.yml>.\n",
      );
      expect(
        checkDocumentation(scratch).failures.some(
          (f) => f.check === "links" && f.message.includes("private design document"),
        ),
      ).toBe(true);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  });

  it("fails when a downloadable example violates its canonical schema", () => {
    const scratch = copyDocsFixture();
    try {
      writeFileSync(
        join(scratch, "docs/user/examples/provisioning-declaration.json"),
        JSON.stringify({ wyrwood: { accessGroup: -1 } }, null, 2) + "\n",
      );

      const { failures } = checkDocumentation(scratch);
      expect(
        failures.some(
          (f) => f.check === "examples" && f.where.includes("provisioning-declaration.json"),
        ),
      ).toBe(true);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  });
});
