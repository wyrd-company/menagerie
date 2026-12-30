// The Hosts screen lists what moves left on each host, also for a name that no
// workspace has any more, and keeps a host that holds a copy.
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import type { HostCopy } from "../api/types.ts";
import { HostsScreen } from "../screens/Hosts.tsx";
import { host, hostsState, moveJob, refusal, stubService } from "../test-moves.ts";

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

const copy = (workspace: string, state: HostCopy["state"] = "old"): HostCopy => ({
  workspace,
  state,
  bytes: 2.5e9,
  volumes: ["data", "cache"],
  at: "2026-12-29T10:00:00Z",
});

function open(reply: () => unknown, ...hosts: Parameters<typeof hostsState>) {
  const calls = stubService(({ method }) => (method === "POST" ? reply() : undefined));
  render(<HostsScreen {...hostsState(...hosts)} />);
  return calls;
}

test("removes the copy of a workspace that no longer exists once its name is typed", async () => {
  const name = "ancien projet";
  const calls = open(
    () => Response.json(moveJob(name, "unbind"), { status: 202 }),
    host("build", { copies: [copy(name)] }),
  );
  const row = within(screen.getByRole("listitem", { name: `Old copy of ${name} on build` }));
  expect(row.getByText("2.5 GB")).toBeInTheDocument();
  expect(row.getByText("Volumes: data, cache")).toBeInTheDocument();
  expect(row.getByText("No workspace has this name now.")).toBeInTheDocument();
  await userEvent.click(row.getByRole("button", { name: "Remove copy" }));
  const field = row.getByLabelText("Type the workspace's name");
  expect(field).toHaveFocus();
  await userEvent.type(field, "ancien");
  expect(row.getByRole("button", { name: "Delete this copy" })).toBeDisabled();
  await userEvent.type(field, " projet");
  await userEvent.click(row.getByRole("button", { name: "Delete this copy" }));
  expect(calls).toEqual([
    {
      method: "POST",
      path: "/api/jobs",
      body: { operation: "remove-copy", host: "build", workspace: name },
    },
  ]);
  expect(window.location.search).toBe("?job=move-1");
});

test("shows why a copy of a moving workspace stays, and whose the workspace is", async () => {
  open(
    () => refusal(409, "workspace-moving", "workspace-moving"),
    host("office", { workspaces: ["sample"] }),
    host("build", { copies: [copy("sample", "incomplete")] }),
  );
  const row = within(screen.getByRole("listitem", { name: "Incomplete copy of sample on build" }));
  expect(row.getByText("The workspace is on office.")).toBeInTheDocument();
  await userEvent.click(row.getByRole("button", { name: "Remove copy" }));
  await userEvent.type(row.getByLabelText("Type the workspace's name"), "sample");
  await userEvent.click(row.getByRole("button", { name: "Delete this copy" }));
  expect(await row.findByRole("alert")).toHaveTextContent(
    "A move of this workspace has not finished.",
  );
  await userEvent.click(row.getByRole("button", { name: "Keep copy" }));
  expect(row.getByRole("button", { name: "Remove copy" })).toHaveFocus();
});

test("keeps a host that is away from losing its copies", () => {
  open(() => undefined, host("build", { connected: false, copies: [copy("sample")] }));
  const row = within(screen.getByRole("listitem", { name: "Old copy of sample on build" }));
  expect(row.getByRole("button", { name: "Remove copy" })).toBeDisabled();
  expect(row.getByRole("button", { name: "Remove copy" })).toHaveAccessibleDescription(
    "build has to be connected to remove it.",
  );
  expect(screen.getByRole("button", { name: "Remove host" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Remove host" })).toHaveAccessibleDescription(
    "Remove this host’s copies before removing the host.",
  );
});
