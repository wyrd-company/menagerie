import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import type { Hosts } from "../api/types.ts";
import { HostsScreen } from "./Hosts.tsx";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const data: Hosts = {
  controllerHostKey: "SHA256:controller-key",
  hosts: [],
  pending: [
    { name: "build", fingerprint: "SHA256:agent/key", address: "192.0.2.5", replaces: true },
    { name: "build", fingerprint: "SHA256:another/key", address: "192.0.2.6", replaces: true },
  ],
};

test("shows which key replaces a host and approves the fingerprint on the chosen row", async () => {
  const user = userEvent.setup();
  const call = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));
  const refresh = vi.fn(async () => {});
  render(<HostsScreen data={data} error={null} refresh={refresh} />);

  const entries = screen.getAllByRole("listitem", { name: "build" });
  const row = within(entries[0]!);
  expect(row.getByText("SHA256:agent/key")).toBeVisible();
  expect(row.getByText(/compare this fingerprint/i)).toBeVisible();
  expect(row.getByText(/replaces the key for build/i)).toBeVisible();
  await user.click(row.getByRole("button", { name: "Approve host" }));
  expect(call).toHaveBeenCalledWith(
    "/api/hosts/build/approvals",
    expect.objectContaining({ method: "POST", body: '{"fingerprint":"SHA256:agent/key"}' }),
  );
  expect(refresh).toHaveBeenCalledOnce();
});

test("copies the controller host key and a valid host name into the configuration", async () => {
  const user = userEvent.setup();
  render(<HostsScreen data={data} error={null} refresh={async () => {}} />);

  await user.click(screen.getByRole("button", { name: "Add a host" }));
  await user.type(screen.getByLabelText("Host name (optional)"), "sample-01");
  await user.click(screen.getByRole("button", { name: "Copy configuration" }));
  expect(await navigator.clipboard.readText()).toBe(
    'controller:\n  address: ssh://controller.example:8022\n  host-key: "SHA256:controller-key"\n  name: "sample-01"',
  );
  expect(screen.getByRole("status")).toHaveTextContent("Copied");
});

const old = {
  name: "old",
  fingerprint: "SHA256:old",
  connected: true,
  reportedAt: "2026-12-28T09:00:00Z",
  updateNeeded: false,
  menagerieVersion: "0.6.3",
  architecture: "amd64",
  freeBytes: 1024,
  credentials: null,
  nameTaken: [],
  workspaces: [],
  takeover: null,
} satisfies Hosts["hosts"][number];
const keeping = { ...old, name: "keeping", workspaces: ["shared", "extra"] };
const waiting = {
  state: "waiting",
  offerId: "import",
  brings: {
    workspaces: ["shared", "sample"],
    templates: ["Kit"],
    backupRepositories: [],
    policySettings: false,
  },
  confirmed: false,
  nameTaken: [{ name: "shared", host: "keeping" }],
  lacksCredentials: [],
  problem: null,
} satisfies NonNullable<Hosts["hosts"][number]["takeover"]>;
const finish = {
  state: "done",
  offerId: "import",
  at: "2026-12-28T09:00:02Z",
  workspaces: ["sample"],
  replaced: [],
  unfinishedCreates: [],
  templates: [],
  backupRepositories: [],
  policySettings: false,
  nameTaken: waiting.nameTaken,
  kept: [{ kind: "template", name: "Kit", message: "This host called it Old kit." }],
} satisfies NonNullable<Hosts["hosts"][number]["takeover"]>;

test("reads the new list after a takeover changes and confirms just the names shown", async () => {
  const user = userEvent.setup();
  const call = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValueOnce(
      Response.json(
        { error: { kind: "takeover-changed", message: "More names." } },
        { status: 409 },
      ),
    )
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  const initial = { ...data, pending: [], hosts: [{ ...old, takeover: waiting }, keeping] };
  const refresh = vi.fn(async () => {});
  const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  await user.click(screen.getByRole("button", { name: "Take over the rest" }));
  expect(screen.getByRole("alert")).toHaveTextContent("Read the updated list");
  expect(refresh).toHaveBeenCalledOnce();
  rerender(
    <HostsScreen
      data={{
        ...initial,
        hosts: [
          {
            ...old,
            takeover: {
              ...waiting,
              nameTaken: [...waiting.nameTaken, { name: "extra", host: "keeping" }],
            },
          },
          keeping,
        ],
      }}
      error={null}
      refresh={refresh}
    />,
  );
  expect(screen.getByText("extra", { selector: "li span" })).toBeVisible();
  await user.click(screen.getByRole("button", { name: "Take over the rest" }));
  expect(call.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([
    { offerId: "import", nameTaken: ["shared"] },
    { offerId: "import", nameTaken: ["shared", "extra"] },
  ]);
});

test("the report waits for the joining host's next inventory before offering Commit", async () => {
  const user = userEvent.setup();
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const call = vi
    .spyOn(globalThis, "fetch")
    .mockResolvedValue(Response.json({ jobId: "commit-1" }));
  const joined = { ...old, takeover: finish };
  const initial = { ...data, pending: [], hosts: [joined, keeping] };
  const refresh = vi.fn(async () => {});
  const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  await user.click(screen.getByText(/What came with this host/));

  const commit = screen.getByRole("button", { name: "Commit shared" });
  expect(commit).toBeDisabled();
  expect(screen.getByRole("status")).toHaveTextContent("Waiting for old to report once more.");
  rerender(
    <HostsScreen
      data={{
        ...initial,
        hosts: [{ ...joined, reportedAt: "2026-12-28T09:00:02.000400001Z" }, keeping],
      }}
      error={null}
      refresh={refresh}
    />,
  );
  await user.click(commit);
  expect(call).toHaveBeenCalledWith(
    "/api/jobs",
    expect.objectContaining({
      method: "POST",
      body: '{"operation":"commit","workspace":"shared"}',
    }),
  );
  window.history.replaceState(null, "", "/");
});
