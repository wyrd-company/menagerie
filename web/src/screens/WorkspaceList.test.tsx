// The list offers a move when there is another host, shows a running move in
// the workspace's row with its other actions off, and lists the copies that
// moves left.
import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Job, Workspace } from "../api/types.ts";
import {
  StubEventSource,
  host,
  hostsState,
  moveJob,
  refusal,
  stubService,
  workspace,
} from "../test-moves.ts";
import { WorkspaceList } from "./WorkspaceList.tsx";

beforeEach(() => StubEventSource.stub());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  localStorage.clear();
  window.history.replaceState(null, "", "/");
});

const fleet = [host("office"), host("build")];

function open(
  workspaces: () => Workspace[],
  {
    hosts = fleet,
    job,
    post,
  }: { hosts?: typeof fleet; job?: () => Job; post?: () => unknown } = {},
) {
  const calls = stubService(({ method, path }) => {
    if (method === "POST") return post?.() ?? new Response(null, { status: 204 });
    if (path === "/api/workspaces") return { workspaces: workspaces() };
    if (path === "/api/jobs") return { jobs: [] };
    if (path === "/api/templates") return { templates: [] };
    if (path === "/api/jobs/move-1") return job?.();
  });
  render(<WorkspaceList jobId={null} hostFilter={null} hosts={hostsState(...hosts)} />);
  return calls;
}

const actions = async (name: string) =>
  within(await screen.findByRole("group", { name: `Actions for ${name}` }));
const moving = (name: string, more: Partial<Workspace> = {}) =>
  workspace(name, {
    activeJob: { jobId: "move-1", operation: "move", state: "running" },
    ...more,
  });

describe("a workspace's row", () => {
  it("offers a move to another host, with the name in the address", async () => {
    open(() => [workspace("données de test")]);
    const row = await actions("données de test");
    expect(row.getByRole("link", { name: "Move to another host" })).toHaveAttribute(
      "href",
      "/workspaces/donn%C3%A9es%20de%20test/move",
    );
  });

  it("offers no move with one host", async () => {
    open(() => [workspace("sample")], { hosts: [host("office")] });
    const row = await actions("sample");
    expect(row.queryByText("Move to another host")).toBeNull();
  });

  it("shows a running move and turns the other actions off", async () => {
    open(() => [moving("sample")], { job: () => moveJob("sample", "build") });
    const status = within(await screen.findByRole("group", { name: "Move of sample" }));
    expect(status.getByText("Building on build")).toBeInTheDocument();
    expect(status.getByText("office")).toBeInTheDocument();
    expect(status.getByText(/Running for/)).toHaveTextContent("Running for 1m");
    expect(status.getByRole("button", { name: "Cancel move" })).toBeEnabled();
    const row = await actions("sample");
    for (const name of [
      "Policies",
      "Start",
      "Stop",
      "Rebuild",
      "Apply branch",
      "T3 Code token",
      "Move backups",
      "Delete",
    ]) {
      expect(row.getByRole("button", { name }), name).toBeDisabled();
    }
    for (const name of ["Upgrade", "Change answers", "Move to another host"]) {
      expect(row.getByText(name), name).toHaveAttribute("aria-disabled", "true");
    }
    expect(screen.getByRole("link", { name: "move · running" })).toBeInTheDocument();
    // No stream is held open for a phase that reports no progress.
    expect(StubEventSource.open()).toHaveLength(0);
  });

  it("follows the copy's progress and drops the cancel after the switch", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const current = { job: moveJob("sample", "copy"), workspaces: [moving("sample")] };
    open(() => current.workspaces, { job: () => current.job });
    await screen.findByRole("group", { name: "Move of sample" });
    await act(() => vi.advanceTimersByTimeAsync(0));
    const stream = StubEventSource.open()[0]!;
    await act(async () => stream.send("progress", 1, { bytes: 5e9, percent: 10 }));
    expect(screen.getByRole("progressbar", { name: "Copy of sample" })).toHaveAttribute(
      "value",
      "10",
    );
    expect(screen.getByRole("button", { name: "Cancel move" })).toBeInTheDocument();

    current.job = moveJob("sample", "release", {}, { host: "build" });
    current.workspaces = [
      moving("sample", { host: { name: "build", connected: true, reportedAt: null } }),
    ];
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    expect(await screen.findByText("Cleaning up")).toBeInTheDocument();
    expect(screen.queryByRole("progressbar")).toBeNull();
    expect(screen.queryByRole("button", { name: "Cancel move" })).toBeNull();
    expect(StubEventSource.open()).toHaveLength(0);

    // The move ends, and the list is read again.
    current.job = moveJob("sample", "release", {}, { host: "build", state: "succeeded" });
    current.workspaces = [
      workspace("sample", { host: { name: "build", connected: true, reportedAt: null } }),
    ];
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    expect(screen.queryByRole("group", { name: "Move of sample" })).toBeNull();
    expect((await actions("sample")).getByRole("button", { name: "Delete" })).toBeEnabled();
  });

  it("says in plain words that an action met a move", async () => {
    open(() => [workspace("sample", { state: "stopped" })], {
      post: () => refusal(409, "workspace-moving", "workspace-moving"),
    });
    await userEvent.click((await actions("sample")).getByRole("button", { name: "Start" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "A move of this workspace has not finished. Try again when it has ended.",
    );
  });

  it("lists the copies and removes one once the name is typed", async () => {
    const name = "données de test";
    const calls = open(
      () => [
        workspace(name, {
          copies: [
            {
              host: "build",
              state: "old",
              bytes: 4e9,
              volumes: ["data"],
              at: "2026-12-29T10:00:00Z",
            },
          ],
        }),
      ],
      { post: () => Response.json(moveJob(name, "unbind"), { status: 202 }) },
    );
    const copy = within(
      await screen.findByRole("listitem", { name: `Old copy of ${name} on build` }),
    );
    expect(copy.getByText("4 GB")).toBeInTheDocument();
    expect(copy.getByText("Volumes: data")).toBeInTheDocument();
    await userEvent.click(copy.getByRole("button", { name: "Remove copy" }));
    const submit = copy.getByRole("button", { name: "Delete this copy" });
    expect(submit).toBeDisabled();
    await userEvent.type(copy.getByLabelText("Type the workspace's name"), name);
    await userEvent.click(submit);
    expect(calls.filter((call) => call.method === "POST")).toEqual([
      {
        method: "POST",
        path: "/api/jobs",
        body: { operation: "remove-copy", host: "build", workspace: name },
      },
    ]);
  });

  it("keeps a moving workspace's copies", async () => {
    open(
      () => [
        moving("sample", {
          copies: [
            {
              host: "build",
              state: "incomplete",
              bytes: 1,
              volumes: [],
              at: "2026-12-29T10:00:00Z",
            },
          ],
        }),
      ],
      { job: () => moveJob("sample", "copy") },
    );
    await screen.findByRole("group", { name: "Move of sample" });
    const copy = within(
      await screen.findByRole("listitem", { name: "Incomplete copy of sample on build" }),
    );
    expect(copy.getByRole("button", { name: "Remove copy" })).toBeDisabled();
    expect(copy.getByText(/Remove the copy when the move has ended/)).toBeInTheDocument();
  });
});
