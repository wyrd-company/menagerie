import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import type { Hosts, Job } from "../api/types.ts";
import { HostsScreen } from "./Hosts.tsx";

afterEach(() => {
  cleanup();
  localStorage.clear();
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
  expect(row.getByText(/retires the current key for build/i)).toBeVisible();
  expect(row.getByText(/reject the key, set a different/i)).toBeVisible();
  await user.click(row.getByRole("button", { name: "Approve host" }));
  expect(call).toHaveBeenCalledWith(
    "/api/hosts/build/approvals",
    expect.objectContaining({ method: "POST", body: '{"fingerprint":"SHA256:agent/key"}' }),
  );
  expect(refresh).toHaveBeenCalledOnce();
  expect(screen.getByRole("status")).toHaveTextContent("Approved the key for build.");
  expect(screen.getByRole("status")).toHaveFocus();
});

test("copies the controller host key and a valid host name into the configuration", async () => {
  const user = userEvent.setup();
  render(<HostsScreen data={data} error={null} refresh={async () => {}} />);

  await user.click(screen.getByRole("button", { name: "Add a host" }));
  await user.type(screen.getByLabelText("Host name (optional)"), "sample-01");
  await user.click(screen.getByRole("button", { name: "Copy configuration" }));
  expect(await navigator.clipboard.readText()).toMatch(
    /workspace-root: \/path\/to\/workspaces\nwyrwood-directory: \/run\/wyrwood\ncontroller:[\s\S]*host-key: "SHA256:controller-key"\n {2}name: "sample-01"\n$/,
  );
  const setup = within(screen.getByRole("region", { name: "Add a host" }));
  expect(setup.getByRole("status")).toHaveTextContent("Copied");
  await user.click(setup.getByRole("radio", { name: "Existing Menagerie install" }));
  await user.click(setup.getByRole("button", { name: "Copy configuration" }));
  expect(await navigator.clipboard.readText()).toMatch(
    /^controller:[\s\S]*host-key: "SHA256:controller-key"\n {2}name: "sample-01"\n$/,
  );
  expect(setup.getByText(/Keep the existing/)).toHaveTextContent(
    "oidc, listen, agents, template-versions and alerts",
  );
  expect(setup.getByText(/The configuration shows the controller fingerprint/)).toHaveTextContent(
    "the agent fingerprint in its log with the one under Waiting for approval",
  );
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
  copies: [],
  workspaces: [],
  takeover: null,
} satisfies Hosts["hosts"][number];
const keeping = { ...old, name: "keeping", workspaces: ["shared", "extra"] };
const blockedReason =
  "Approve and Reject are off because a pending key changed. Compare the keys again.";

test("keeps a stale approval visible and protects the next key across the refresh", async () => {
  const user = userEvent.setup();
  const call = vi
    .spyOn(globalThis, "fetch")
    .mockImplementation(async () =>
      Response.json({ error: { kind: "unknown-host", message: "Gone." } }, { status: 404 }),
    );
  const refresh = vi.fn(async () => {});
  const { rerender } = render(<HostsScreen data={data} error={null} refresh={refresh} />);
  await user.click(screen.getAllByRole("button", { name: "Approve host" })[0]!);
  rerender(
    <HostsScreen
      data={{ ...data, pending: data.pending.slice(1) }}
      error={null}
      refresh={refresh}
    />,
  );
  const approve = screen.getByRole("button", { name: "Approve host" });
  expect(approve).toBeDisabled();
  expect(screen.getByRole("status")).toHaveFocus();
  await user.click(approve);
  expect(call).toHaveBeenCalledOnce();
  expect(screen.getByRole("status")).toHaveTextContent(
    /no longer waiting.*compare its fingerprint again/,
  );
  expect(approve).toHaveAccessibleDescription(/no longer waiting/);
  expect(screen.getByRole("button", { name: "Reject" })).toHaveAccessibleDescription(
    /no longer waiting/,
  );
  expect(screen.queryByText(blockedReason)).not.toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: "Review pending keys" }));
  expect(approve).toBeEnabled();
  expect(approve).not.toHaveAttribute("aria-describedby");
  expect(screen.getByRole("status")).toHaveFocus();
});

test("explains duplicate names on a connected host and how to enroll another machine", () => {
  render(
    <HostsScreen
      data={{ ...data, hosts: [{ ...old, name: "build", fingerprint: null }] }}
      error={null}
      refresh={async () => {}}
    />,
  );
  expect(screen.getAllByText(/controller is using build as its own host/)).toHaveLength(2);
  for (const hint of screen.getAllByText(/reject the key, set a different/i)) {
    expect(hint).toHaveTextContent("controller.name on it and restart Menagerie there");
  }
});

test("explains an update and why a host with workspaces cannot be removed", () => {
  render(
    <HostsScreen
      data={{ ...data, pending: [], hosts: [{ ...keeping, updateNeeded: true }] }}
      error={null}
      refresh={async () => {}}
    />,
  );
  expect(screen.getByText(/Update whichever is older/)).toBeVisible();
  const remove = screen.getByRole("button", { name: "Remove host" });
  expect(remove).toBeDisabled();
  expect(remove).toHaveAccessibleDescription(/Delete this host’s workspaces/);
});

test("a host with only a taken folder can be removed and the result receives focus", async () => {
  const user = userEvent.setup();
  const call = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));
  const refresh = vi.fn(async () => {});
  render(
    <HostsScreen
      data={{ ...data, pending: [], hosts: [{ ...old, nameTaken: ["shared"] }] }}
      error={null}
      refresh={refresh}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Remove host" }));
  const dialog = within(screen.getByRole("group", { name: "Remove old" }));
  expect(dialog.getByText(/The folder shared stays on old/)).toHaveTextContent(
    "Menagerie can no longer back up or delete the files there.",
  );
  await user.click(dialog.getByRole("button", { name: "Remove host" }));
  expect(call).toHaveBeenCalledWith(
    "/api/hosts/old",
    expect.objectContaining({ method: "DELETE" }),
  );
  expect(screen.getByRole("status")).toHaveTextContent("Removed old.");
  expect(screen.getByRole("status")).toHaveFocus();
});

test("rejecting a key announces the result and moves focus", async () => {
  const user = userEvent.setup();
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));
  render(
    <HostsScreen
      data={{ ...data, pending: data.pending.slice(0, 1) }}
      error={null}
      refresh={async () => {}}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Reject" }));
  expect(screen.getByRole("status")).toHaveTextContent("Rejected the key for build.");
  expect(screen.getByRole("status")).toHaveFocus();
});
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

test.each(["Keep host", "Dismiss reminder", "Remove host"])(
  "%s keeps pending keys blocked with an explanation until they are reviewed",
  async (action) => {
    const user = userEvent.setup();
    const call = vi.spyOn(globalThis, "fetch").mockImplementation(async (path, init) => {
      if (path === "/api/jobs") return Response.json({ jobs: [] });
      if (init?.method === "DELETE") return new Response(null, { status: 204 });
      return Response.json({ error: { kind: "unknown-host", message: "Gone." } }, { status: 404 });
    });
    const hosts = [{ ...old, takeover: finish, reportedAt: "2026-12-28T09:00:04Z" }, keeping];
    const refresh = async () => {};
    const { rerender } = render(
      <HostsScreen data={{ ...data, hosts }} error={null} refresh={refresh} />,
    );
    await user.click(screen.getAllByRole("button", { name: "Approve host" })[0]!);
    rerender(
      <HostsScreen
        data={{ ...data, hosts, pending: data.pending.slice(1) }}
        error={null}
        refresh={refresh}
      />,
    );

    if (action === "Dismiss reminder") {
      await user.click(screen.getByRole("button", { name: action }));
    } else {
      const host = screen.getByRole("listitem", { name: "old" });
      await user.click(within(host).getByRole("button", { name: "Remove host" }));
      const confirmation = within(screen.getByRole("group", { name: "Remove old" }));
      await user.click(confirmation.getByRole("button", { name: action }));
    }
    if (action === "Remove host") {
      rerender(
        <HostsScreen
          data={{ ...data, hosts: [keeping], pending: data.pending.slice(1) }}
          error={null}
          refresh={refresh}
        />,
      );
      expect(screen.queryByRole("listitem", { name: "old" })).not.toBeInTheDocument();
    }
    const approve = screen.getByRole("button", { name: "Approve host" });
    const reject = screen.getByRole("button", { name: "Reject" });
    expect(approve).toBeDisabled();
    expect(reject).toBeDisabled();
    expect(screen.getByText(blockedReason)).toBeVisible();
    expect(approve).toHaveAccessibleDescription(blockedReason);
    expect(reject).toHaveAccessibleDescription(blockedReason);
    await user.click(approve);
    expect(call.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Review pending keys" }));
    expect(approve).toBeEnabled();
    expect(reject).toBeEnabled();
    expect(screen.queryByText(blockedReason)).not.toBeInTheDocument();
    expect(approve).not.toHaveAttribute("aria-describedby");
    expect(reject).not.toHaveAttribute("aria-describedby");
  },
);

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
  expect(screen.getByText(/Read the updated list/)).toBeVisible();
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
  expect(screen.getByText("extra", { selector: "li span" }).closest("li")).toHaveTextContent(
    "Newly taken. extra on old stays there and stops backing up",
  );
  expect(screen.getByText(/More names are taken. Read the marked folders/)).toBeVisible();
  expect(screen.getByText(/this host’s card will offer Commit/)).toBeVisible();
  const confirm = screen.getByRole("button", { name: "Take over the rest" });
  expect(confirm).toBeDisabled();
  await user.click(screen.getByRole("button", { name: "I’ve read the updated list" }));
  expect(confirm).toHaveFocus();
  await user.click(confirm);
  expect(call.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([
    { offerId: "import", nameTaken: ["shared"] },
    { offerId: "import", nameTaken: ["shared", "extra"] },
  ]);
  expect(
    screen.getByText("Names confirmed for old. Waiting for this host to join.").parentElement,
  ).toHaveFocus();
});

test("an offer replaced on refresh leaves its refusal visible", async () => {
  const user = userEvent.setup();
  vi.spyOn(globalThis, "fetch").mockResolvedValue(
    Response.json({ error: { kind: "unknown-offer", message: "Gone." } }, { status: 404 }),
  );
  const initial = { ...data, pending: [], hosts: [{ ...old, takeover: waiting }, keeping] };
  const refresh = vi.fn(async () => {});
  const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  await user.click(screen.getByRole("button", { name: "Take over the rest" }));
  rerender(
    <HostsScreen
      data={{
        ...initial,
        hosts: [{ ...old, takeover: { ...waiting, offerId: "another" } }, keeping],
      }}
      error={null}
      refresh={refresh}
    />,
  );
  expect(screen.getByText(/takeover changed.*updated details/i).parentElement).toHaveFocus();
});

test("an old collision under a new waiting offer still backs up", () => {
  render(
    <HostsScreen
      data={{
        ...data,
        pending: [],
        hosts: [{ ...old, nameTaken: ["shared"], takeover: waiting }, keeping],
      }}
      error={null}
      refresh={async () => {}}
    />,
  );
  expect(screen.getByText(/stops backing up when this host finishes joining/)).toBeVisible();
  expect(screen.queryByText(/is not backed up/)).not.toBeInTheDocument();
});

test("a closed report has the Commit reminder, which waits for the joining host's next inventory", async () => {
  const user = userEvent.setup();
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const call = vi
    .spyOn(globalThis, "fetch")
    .mockImplementation(async (_, init) =>
      init?.method === "POST" ? Response.json({ jobId: "commit-1" }) : Response.json({ jobs: [] }),
    );
  const joined = {
    ...old,
    takeover: { ...finish, offerId: "closed-report" },
    nameTaken: ["shared"],
  };
  const initial = { ...data, pending: [], hosts: [joined, keeping] };
  const refresh = vi.fn(async () => {});
  const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  expect(screen.getByText(/What came with this host/).closest("details")).not.toHaveAttribute(
    "open",
  );

  const commit = screen.getByRole("button", { name: "Commit shared" });
  expect(commit).toBeDisabled();
  expect(screen.getByText("Waiting for old to report once more.")).toBeVisible();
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

test.each([true, false])(
  "recognizes a Commit from this visit by job ID (storage available: %s)",
  async (stored) => {
    const user = userEvent.setup();
    if (!stored)
      vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
        throw new Error("Storage disabled");
      });
    vi.spyOn(window, "scrollTo").mockImplementation(() => {});
    let jobs: Partial<Job>[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation(async (_, init) =>
      init?.method === "POST" ? Response.json({ jobId: "my-commit" }) : Response.json({ jobs }),
    );
    const takeover = { ...finish, offerId: "recorded" };
    const initial = {
      ...data,
      pending: [],
      hosts: [
        { ...old, takeover, reportedAt: "2026-12-28T09:00:04Z", nameTaken: ["shared"] },
        keeping,
      ],
    };
    const refresh = async () => {};
    const first = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
    await user.click(screen.getByRole("button", { name: "Commit shared" }));
    await waitFor(() => expect(window.location.search).toContain("my-commit"));
    first.unmount();
    jobs = [
      {
        jobId: "my-commit",
        state: "succeeded",
        host: "keeping",
        workspace: "shared",
        operation: "commit",
        createdAt: "2026-12-28T09:00:01Z",
      },
    ];
    const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Commit shared" })).not.toBeInTheDocument(),
    );
    if (stored)
      await waitFor(() =>
        expect(localStorage.getItem("menagerie.takeover.recorded")).toContain(
          '"handled":["shared"]',
        ),
      );
    rerender(
      <HostsScreen data={{ ...initial, hosts: [keeping] }} error={null} refresh={refresh} />,
    );
    expect(localStorage.getItem("menagerie.takeover.recorded")).toBeNull();
    window.history.replaceState(null, "", "/");
  },
);

test("a Commit from the other host or before the first report leaves the reminder visible", async () => {
  const user = userEvent.setup();
  const job = {
    jobId: "older-commit",
    state: "succeeded",
    host: "keeping",
    workspace: "shared",
    operation: "commit",
    createdAt: "2026-12-28T09:00:03Z",
  } satisfies Partial<Job>;
  const loaded = vi.spyOn(globalThis, "fetch").mockImplementation(async () =>
    Response.json({
      jobs: [job, { ...job, jobId: "other-host", host: "old", createdAt: "2026-12-28T09:00:05Z" }],
    }),
  );
  const initial = {
    ...data,
    pending: [],
    hosts: [
      {
        ...old,
        takeover: { ...finish, offerId: "old-jobs" },
        reportedAt: "2026-12-28T09:00:04Z",
        nameTaken: ["shared"],
      },
      keeping,
    ],
  };
  const refresh = async () => {};
  const first = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  await waitFor(() => expect(loaded).toHaveBeenCalled());
  expect(screen.getByRole("button", { name: "Commit shared" })).toBeEnabled();
  await user.click(screen.getByRole("button", { name: "Dismiss reminder" }));
  expect(screen.getByRole("heading", { name: "old" })).toHaveFocus();
  expect(screen.getByText("Commit reminder dismissed for shared.")).toBeVisible();
  first.unmount();
  render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  expect(screen.queryByRole("button", { name: "Commit shared" })).not.toBeInTheDocument();
});

test("a takeover status accounts for newly taken names and waits for the joining host's report", async () => {
  const user = userEvent.setup();
  vi.spyOn(globalThis, "fetch").mockImplementation(async (path) =>
    path === "/api/jobs" ? Response.json({ jobs: [] }) : new Response(null, { status: 204 }),
  );
  const initial = { ...data, pending: [], hosts: [{ ...old, takeover: waiting }, keeping] };
  const refresh = async () => {};
  const { rerender } = render(<HostsScreen data={initial} error={null} refresh={refresh} />);
  const show = (host: Hosts["hosts"][number]) =>
    rerender(
      <HostsScreen data={{ ...initial, hosts: [host, keeping] }} error={null} refresh={refresh} />,
    );
  await user.click(screen.getByRole("button", { name: "Take over the rest" }));
  expect(screen.getByText(/Names confirmed for old/)).toBeVisible();
  show({
    ...old,
    takeover: { ...waiting, nameTaken: [...waiting.nameTaken, { name: "extra", host: "keeping" }] },
  });
  expect(screen.getByText(/More names are taken on old/)).toBeVisible();
  expect(screen.queryByText(/Names confirmed for old/)).not.toBeInTheDocument();

  await user.click(screen.getByRole("button", { name: "I’ve read the updated list" }));
  await user.click(screen.getByRole("button", { name: "Take over the rest" }));
  show({ ...old, takeover: finish });
  expect(screen.getByText("Waiting for old to finish joining.")).toBeVisible();
  show({ ...old, takeover: finish, reportedAt: "2026-12-28T09:00:03Z" });
  expect(screen.getByText(/old joined/)).toBeVisible();
});
