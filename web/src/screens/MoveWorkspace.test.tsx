// The move page asks for a plan when a destination is chosen, shows what the
// move would do or why it cannot, and starts it with the chosen volumes.
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Host, MovePlan, Workspace } from "../api/types.ts";
import {
  host,
  hostsState,
  movePlan,
  moveJob,
  refusal,
  stubService,
  workspace,
} from "../test-moves.ts";
import { MoveWorkspace } from "./MoveWorkspace.tsx";

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

const fleet: Host[] = [
  host("office"),
  host("build", { architecture: "arm64" }),
  host("attic", { connected: false }),
  host("spare"),
];

function open({
  plans = {},
  start,
  name = "sample",
  current = workspace(name),
  hosts = fleet,
}: {
  plans?: Record<string, MovePlan | Response | Promise<MovePlan>>;
  start?: () => unknown;
  name?: string;
  current?: Workspace;
  hosts?: Host[];
} = {}) {
  const calls = stubService(({ method, path, body }) => {
    if (path === "/api/workspaces") return { workspaces: [current] };
    if (path === `/api/workspaces/${encodeURIComponent(name)}/move-plans`) {
      return plans[(body as { host: string }).host];
    }
    if (path === "/api/jobs" && method === "POST") return start?.();
  });
  render(<MoveWorkspace workspace={name} jobId={null} hosts={hostsState(...hosts)} />);
  return calls;
}

const destination = (name: string) => screen.findByRole("radio", { name: new RegExp(`^${name}`) });
const moveButton = () => screen.queryByRole("button", { name: "Move workspace" });
const posted = (calls: ReturnType<typeof open>, path: string) =>
  calls.filter((call) => call.method === "POST" && call.path === path).map((call) => call.body);

describe("the move page", () => {
  it("offers the other hosts, and says why one cannot be chosen", async () => {
    open();
    expect(await destination("build")).toBeEnabled();
    expect(screen.queryByRole("radio", { name: /^office/ })).toBeNull();
    const away = await destination("attic");
    expect(away).toBeDisabled();
    expect(away.closest("label")).toHaveTextContent("It is not connected.");
    expect(moveButton()).toBeNull();
  });

  it("says that it measures, and lets another host be chosen meanwhile", async () => {
    let answer!: (plan: MovePlan) => void;
    const late = new Promise<MovePlan>((resolve) => (answer = resolve));
    const calls = open({ plans: { build: late, spare: movePlan({ bytes: 2e9 }) } });
    await userEvent.click(await destination("build"));
    expect(screen.getByRole("status")).toHaveTextContent(
      "Measuring sample for a move to build. A large workspace can take a minute or more.",
    );
    expect(await destination("spare")).toBeEnabled();
    expect(moveButton()).toBeNull();

    await userEvent.click(await destination("spare"));
    expect(await screen.findByText("Plan for the move to", { exact: false })).toHaveTextContent(
      "Plan for the move to spare",
    );
    // The answer for the host chosen first comes late.
    await act(async () => {
      answer(movePlan({ refusals: [{ kind: "x", message: "too late" }] }));
      await late;
    });
    expect(screen.queryByText("too late")).toBeNull();
    expect(screen.getByRole("heading", { name: "Plan for the move to spare" })).toBeInTheDocument();
    expect(posted(calls, "/api/workspaces/sample/move-plans")).toEqual([
      { host: "build" },
      { host: "spare" },
    ]);
  });

  it("shows every refusal at once and offers no move", async () => {
    open({
      plans: {
        build: movePlan({
          bytes: null,
          files: null,
          refusals: [
            { kind: "no-space", message: "build has 1 GB free, and the folder has 120 GB" },
            { kind: "writer", message: "the container db mounts the volume data" },
          ],
        }),
      },
    });
    await userEvent.click(await destination("build"));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("sample cannot move to build.");
    expect(within(alert).getAllByRole("listitem")).toHaveLength(2);
    expect(alert).toHaveTextContent("build has 1 GB free");
    expect(alert).toHaveTextContent("the container db mounts the volume data");
    expect(moveButton()).toBeNull();
    expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled();
  });

  it("shows what the move takes and what it leaves behind", async () => {
    open({
      plans: {
        spare: movePlan({
          hasCopy: true,
          volumes: [
            { name: "data", bytes: 3e9, selected: true },
            { name: "cache", bytes: 1e6, selected: false },
          ],
          externalVolumes: ["shared-models"],
          bindSources: ["/srv/datasets"],
        }),
      },
    });
    await userEvent.click(await destination("spare"));
    expect(await screen.findByText("Folder size")).toBeInTheDocument();
    expect(screen.getByText("Folder size").nextElementSibling).toHaveTextContent("120 GB");
    expect(screen.getByText("Files").nextElementSibling).toHaveTextContent(
      new Intl.NumberFormat().format(1_234_567),
    );
    expect(screen.getByText("Architecture").nextElementSibling).toHaveTextContent("amd64 → amd64");
    expect(screen.getByText(/is stopped until the copy is done/)).toHaveTextContent(
      "sample is stopped until the copy is done and it has started on spare.",
    );
    expect(screen.getByText(/only what changed is copied/)).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: /data 3 GB/ })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: /cache 1 MB/ })).not.toBeChecked();
    expect(screen.getByText("shared-models")).toBeInTheDocument();
    expect(screen.getByText("/srv/datasets")).toBeInTheDocument();
    expect(screen.getByText(/nothing else may write/)).toHaveTextContent(
      "Until sample has started on spare, nothing else may write to its folder or a chosen volume. That includes scheduled jobs",
    );
    expect(screen.queryByText(/differ in architecture/)).toBeNull();
    expect(moveButton()).toBeEnabled();
  });

  it("warns when the architectures differ and chooses what the plan chose", async () => {
    open({
      plans: {
        build: movePlan({
          architecture: "arm64",
          volumes: [{ name: "data", bytes: 3e9, selected: false }],
        }),
      },
    });
    await userEvent.click(await destination("build"));
    expect(await screen.findByText(/differ in architecture/)).toHaveTextContent(
      "(amd64 and arm64). Dependencies and build output in the folder are copied as they are and have to be installed or built again.",
    );
    expect(screen.getByRole("checkbox", { name: /data/ })).not.toBeChecked();
    expect(screen.getByText(/None is chosen at first/)).toBeInTheDocument();
  });

  it("starts the move with the chosen volumes and follows its job", async () => {
    const calls = open({
      plans: {
        spare: movePlan({
          volumes: [
            { name: "data", bytes: 1, selected: true },
            { name: "cache", bytes: 1, selected: false },
            { name: "db", bytes: 1, selected: true },
          ],
        }),
      },
      start: () => moveJob("sample", "check"),
    });
    await userEvent.click(await destination("spare"));
    await userEvent.click(await screen.findByRole("checkbox", { name: /^data/ }));
    await userEvent.click(screen.getByRole("checkbox", { name: /^cache/ }));
    await userEvent.click(moveButton()!);
    await waitFor(() => expect(window.location.pathname).toBe("/workspaces/sample/move"));
    expect(window.location.search).toBe("?job=move-1");
    expect(posted(calls, "/api/jobs")).toEqual([
      { operation: "move", workspace: "sample", host: "spare", volumes: ["cache", "db"] },
    ]);
  });

  it("shows the refusals that the start found", async () => {
    open({
      plans: { spare: movePlan() },
      start: () => refusal(409, "move-refused", "spare has a folder of this name"),
    });
    await userEvent.click(await destination("spare"));
    await userEvent.click(await screen.findByRole("button", { name: "Move workspace" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("spare has a folder of this name");
    expect(moveButton()).toBeNull();
  });

  it("says in plain words that the workspace is already being moved", async () => {
    open({ plans: { spare: refusal(409, "workspace-moving", "workspace-moving") } });
    await userEvent.click(await destination("spare"));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "A move of this workspace has not finished. Try again when it has ended.",
    );
  });

  it("offers no move while the workspace has a move", async () => {
    open({
      current: workspace("sample", {
        activeJob: { jobId: "move-1", operation: "move", state: "running" },
      }),
      plans: { spare: movePlan() },
    });
    expect(await screen.findByText("This workspace is already moving.")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Show the running job" })).toHaveAttribute(
      "href",
      "/workspaces/sample/move?job=move-1",
    );
    await userEvent.click(await destination("spare"));
    expect(await screen.findByRole("button", { name: "Move workspace" })).toBeDisabled();
  });

  it("asks about a workspace whose name has spaces and other letters", async () => {
    const name = "données de test";
    const calls = open({ name, plans: { spare: movePlan() } });
    await userEvent.click(await destination("spare"));
    await screen.findByRole("button", { name: "Move workspace" });
    expect(calls.map((call) => call.path)).toContain(
      "/api/workspaces/donn%C3%A9es%20de%20test/move-plans",
    );
  });
});
