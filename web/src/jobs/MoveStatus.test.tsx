// A running move in the console: where it is in plain words, how far its copy
// is, what it waits for, and what a manager can do about it.
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Host, Job } from "../api/types.ts";
import { StubEventSource, host, moveJob, refusal, stubService } from "../test-moves.ts";
import { JobPanel } from "./JobPanel.tsx";

beforeEach(() => StubEventSource.stub());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const fleet: Host[] = [host("office"), host("build")];
const name = "sample";

function open(job: Job, hosts = fleet, reply?: (path: string) => unknown) {
  const current = { job };
  const calls = stubService(({ method, path }) => {
    if (method === "POST") return reply?.(path) ?? new Response(null, { status: 204 });
    if (path === "/api/jobs/move-1") return current.job;
  });
  render(<JobPanel jobId="move-1" hosts={hosts} />);
  return { current, calls };
}

const stream = () => StubEventSource.open()[0]!;
let eventId = 0;
const state = (phase: string) =>
  act(async () =>
    stream().send("state", ++eventId, { state: "running", phase, deadline: null, limit: null }),
  );
const move = () => screen.findByRole("group", { name: `Move of ${name}` });
const posts = (calls: ReturnType<typeof open>["calls"]) =>
  calls.filter((call) => call.method === "POST").map((call) => call.path);
const cancelButton = () => screen.queryByRole("button", { name: "Cancel move" });

describe("a move's console", () => {
  it("names each phase in plain words and says where from and to", async () => {
    open(moveJob(name, "check"));
    const status = within(await move());
    expect(status.getByText("office")).toBeInTheDocument();
    expect(status.getByText("build")).toBeInTheDocument();
    const words = {
      check: "Checking",
      build: "Building on build",
      stop: "Stopping",
      copy: "Copying",
      start: "Starting on build",
      switch: "Switching",
      release: "Cleaning up",
      undo: "Undoing",
    };
    for (const [phase, label] of Object.entries(words)) {
      await state(phase);
      expect(status.getByRole("status", { name: "" })).toHaveTextContent(label);
    }
    expect(
      within(screen.getByRole("list", { name: "Phases" })).getByText("Switching"),
    ).toBeTruthy();
    expect(screen.getByRole("list", { name: "Job time" })).toHaveTextContent("Elapsed 1m");
    expect(screen.getByRole("heading", { name: `Move ${name}` })).toBeInTheDocument();
  });

  it("shows how far the copy is, and only during the copy", async () => {
    open(moveJob(name, "copy"));
    await move();
    expect(screen.queryByRole("progressbar")).toBeNull();
    await state("copy");
    await act(async () => stream().send("progress", ++eventId, { bytes: 3.2e9, percent: 42 }));
    const bar = screen.getByRole("progressbar", { name: `Copy of ${name}` });
    expect(bar).toHaveAttribute("value", "42");
    expect(bar).toHaveAttribute("aria-valuetext", "42%, 3.2 GB copied");
    expect(screen.getByText(/42% · 3\.2 GB copied/)).toBeInTheDocument();
    expect(screen.queryByText(/\[progress\]/)).toBeNull();
    await state("start");
    expect(screen.queryByRole("progressbar")).toBeNull();
  });

  it("can be cancelled until the switch", async () => {
    const { calls } = open(moveJob(name, "copy"), fleet, () =>
      Response.json(moveJob(name, "copy"), { status: 202 }),
    );
    await move();
    await state("copy");
    expect(cancelButton()).toHaveAccessibleDescription(
      "If you cancel, sample starts again where it was, on office.",
    );
    await userEvent.click(cancelButton()!);
    expect(posts(calls)).toEqual(["/api/jobs/move-1/cancel"]);
    expect(
      await screen.findByText("Cancelling. sample starts again where it was, on office."),
    ).toBeInTheDocument();
    await state("undo");
    expect(screen.queryByRole("button", { name: /Cancel/ })).toBeNull();
  });

  it.each(["switch", "release", "undo"])("offers no cancel in %s", async (phase) => {
    open(moveJob(name, phase));
    await move();
    expect(cancelButton()).toBeNull();
  });

  it("says when the move switched before the cancel reached it", async () => {
    open(moveJob(name, "start"), fleet, () => refusal(409, "move-switched", "switched"));
    await move();
    await userEvent.click(cancelButton()!);
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The workspace has already switched hosts, so the move can no longer be cancelled.",
    );
  });

  it.each([
    [false, "Waits for build, which is not connected."],
    [true, "Waits for build, which another move is using."],
  ])("says what it waits for (connected: %s)", async (connected, words) => {
    open(moveJob(name, "check", { waitingFor: "destination" }), [
      host("office"),
      host("build", { connected }),
    ]);
    expect(await screen.findByText(words)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "build is off" })).toBeNull();
  });

  it("starts the source only after the manager confirms that the destination is off", async () => {
    const { calls } = open(moveJob(name, "undo", { waitingFor: "destination" }), [
      host("office"),
      host("build", { connected: false }),
    ]);
    await move();
    expect(screen.getByText(/may still run there/)).toHaveTextContent(
      "Waits for build, which is not connected. sample may still run there, so it stays stopped on office until build answers.",
    );
    await userEvent.click(screen.getByRole("button", { name: "build is off" }));
    const confirm = screen.getByRole("group", { name: "Confirm that build is off" });
    expect(confirm).toHaveTextContent(
      "Confirm only if build is switched off. If it is not, sample runs on office and on build at once: two running copies",
    );
    expect(within(confirm).getByRole("button", { name: "Keep waiting" })).toHaveFocus();
    await userEvent.click(within(confirm).getByRole("button", { name: "Keep waiting" }));
    expect(screen.getByRole("button", { name: "build is off" })).toHaveFocus();
    expect(posts(calls)).toEqual([]);

    await userEvent.click(screen.getByRole("button", { name: "build is off" }));
    await userEvent.click(screen.getByRole("button", { name: "Start sample on office" }));
    expect(posts(calls)).toEqual(["/api/jobs/move-1/destination-off"]);
    expect(
      await screen.findByText("Confirmed. sample starts again on office."),
    ).toBeInTheDocument();
  });

  it("says when the undo no longer waits for the destination", async () => {
    open(moveJob(name, "undo", { waitingFor: "destination" }), fleet, () =>
      refusal(409, "job-not-waiting", "no"),
    );
    await userEvent.click(await screen.findByRole("button", { name: "build is off" }));
    await userEvent.click(screen.getByRole("button", { name: "Start sample on office" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The move no longer waits for build.",
    );
  });

  it("follows what the summary says of the move while it runs", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { current } = open(moveJob(name, "check"));
    await move();
    expect(screen.queryByText(/Waits for/)).toBeNull();
    current.job = moveJob(name, "check", { waitingFor: "source" });
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    expect(screen.getByText("Waits for office, which another move is using.")).toBeInTheDocument();
  });

  it("reads the history again after the service restarted", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { current } = open(moveJob(name, "copy", {}, { lastEventId: 9 }));
    await move();
    await act(async () => stream().send("log", 9, { text: "before the restart" }));
    const first = stream();
    current.job = moveJob(name, "copy", {}, { lastEventId: 1 });
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    await waitFor(() => expect(stream()).not.toBe(first));
    expect(stream().url).toBe("/api/jobs/move-1/events");
    await act(async () => stream().send("log", 1, { text: "after the restart" }));
    expect(screen.getByRole("log")).toHaveTextContent("after the restart");
    expect(screen.getByRole("log")).not.toHaveTextContent("before the restart");
  });

  it.each([
    [
      "succeeded",
      null,
      "sample is now on build. The old copy stays on office until you remove it.",
    ],
    ["ended", null, "The move was cancelled. sample is where it was, on office."],
    [
      "failed",
      { kind: "build", message: "exit 1" },
      "The move was undone. sample stays on office.",
    ],
  ])("says where the workspace is once the move has %s", async (result, error, words) => {
    open(moveJob(name, "copy"));
    await move();
    await act(async () => stream().send("result", ++eventId, { state: result, error }));
    expect(screen.getByText(words)).toBeInTheDocument();
    expect(screen.queryByRole("group", { name: `Move of ${name}` })).toBeNull();
    expect(screen.queryByText(/interview/)).toBeNull();
  });
});
