// Stand-ins shared by the tests of a move and of the copies it leaves.
import { vi } from "vitest";
import type { Host, Hosts, Job, MovePlan, Workspace } from "./api/types.ts";

export const host = (name: string, more: Partial<Host> = {}): Host => ({
  name,
  fingerprint: `SHA256:${name}`,
  connected: true,
  reportedAt: "2026-12-30T09:00:00Z",
  updateNeeded: false,
  menagerieVersion: "0.9.0",
  architecture: "amd64",
  freeBytes: 500e9,
  credentials: null,
  workspaces: [],
  nameTaken: [],
  copies: [],
  takeover: null,
  ...more,
});

export const hostsState = (...hosts: Host[]) => ({
  data: { controllerHostKey: "SHA256:controller", hosts, pending: [] } satisfies Hosts,
  error: null,
  refresh: vi.fn(async () => {}),
});

export const workspace = (name: string, more: Partial<Workspace> = {}): Workspace => ({
  name,
  host: { name: "office", connected: true, reportedAt: null },
  state: "running",
  containerId: "c0ffee",
  activeJob: null,
  policies: [],
  needsChoice: [],
  selectionRevision: 0,
  appliedRevision: 0,
  applyFailure: null,
  selectionImported: true,
  xolotlKey: null,
  template: null,
  backupRepository: null,
  appliedVersion: null,
  appliedCommit: null,
  needsUpgrade: false,
  copies: [],
  ...more,
});

export const moveJob = (
  name: string,
  phase: string,
  move: Partial<NonNullable<Job["move"]>> = {},
  more: Partial<Job> = {},
): Job => ({
  jobId: "move-1",
  host: "office",
  workspace: name,
  operation: "move",
  state: "running",
  phase,
  createdAt: new Date(Date.now() - 65_000).toISOString(),
  finishedAt: null,
  lastEventId: 0,
  error: null,
  deadline: null,
  limit: null,
  move: { from: "office", to: "build", waitingFor: null, ...move },
  ...more,
});

export const movePlan = (more: Partial<MovePlan> = {}): MovePlan => ({
  refusals: [],
  bytes: 120e9,
  files: 1_234_567,
  hasCopy: false,
  sourceArchitecture: "amd64",
  architecture: "amd64",
  bindSources: [],
  volumes: [],
  externalVolumes: [],
  ...more,
});

export interface Call {
  method: string;
  path: string;
  body: unknown;
}

/**
 * Answers fetch from `route`, which returns a Response, a value to send as
 * JSON, or undefined for a request it does not know. Returns every request.
 */
export function stubService(route: (call: Call) => unknown): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (path: string, init?: RequestInit) => {
      const call = {
        method: init?.method ?? "GET",
        path,
        body: init?.body ? (JSON.parse(String(init.body)) as unknown) : undefined,
      };
      calls.push(call);
      const reply = await route(call);
      if (reply instanceof Response) return reply;
      if (reply !== undefined) return Response.json(reply);
      return Response.json({ error: { kind: "not-found", message: path } }, { status: 404 });
    }),
  );
  return calls;
}

export const refusal = (status: number, kind: string, message: string) =>
  Response.json({ error: { kind, message } }, { status });

/** The browser's EventSource, whose events a test sends. */
export class StubEventSource extends EventTarget {
  static readonly CLOSED = 2;
  static all: StubEventSource[] = [];
  readyState = 1;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  readonly url: string;
  constructor(url: string) {
    super();
    this.url = url;
    StubEventSource.all.push(this);
  }
  close() {
    this.closed = true;
  }
  send(type: string, id: number, data: unknown) {
    this.dispatchEvent(
      new MessageEvent(type, { data: JSON.stringify(data), lastEventId: String(id) }),
    );
  }
  static open() {
    return StubEventSource.all.filter((source) => !source.closed);
  }
  static stub() {
    StubEventSource.all = [];
    vi.stubGlobal("EventSource", StubEventSource);
  }
}
