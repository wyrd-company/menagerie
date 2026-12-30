import { expect, test, type Page } from "@playwright/test";
import type {
  BackupRepository,
  Host,
  Hosts,
  Job,
  Policies,
  Template,
  Workspace,
} from "../../src/api/types.ts";
import { expectNoHorizontalScroll, reset, shot } from "./support.ts";

const office: Host = {
  name: "office",
  fingerprint: null,
  connected: true,
  reportedAt: "2026-12-28T09:00:00Z",
  updateNeeded: false,
  architecture: "amd64",
  menagerieVersion: "0.6.3",
  freeBytes: 720e9,
  credentials: {
    githubApps: [{ name: "example-org", server: "github.com" }],
    sshKeys: [],
    sshAgent: null,
  },
  workspaces: ["sample-alpha", "sample-gone", "sample-slow"],
  nameTaken: [],
  copies: [],
  takeover: null,
};
const build: Host = {
  ...office,
  name: "build",
  fingerprint: "SHA256:sample-build",
  architecture: "arm64",
  freeBytes: 410e9,
  workspaces: ["sample-gamma"],
};
const remote: Host = {
  ...build,
  name: "remote",
  fingerprint: "SHA256:sample-remote",
  connected: false,
  updateNeeded: true,
  menagerieVersion: "0.6.2",
  workspaces: ["sample-beta"],
};
const away: Host = {
  ...remote,
  name: "away",
  fingerprint: "SHA256:sample-away",
  updateNeeded: false,
  workspaces: ["sample-broken"],
};
const data: Hosts = {
  controllerHostKey: "SHA256:sample-controller",
  hosts: [away, build, office, remote],
  pending: [
    { name: "spare", fingerprint: "SHA256:sample-spare", address: "192.0.2.100", replaces: false },
    {
      name: "build",
      fingerprint: "SHA256:sample-replacement",
      address: "192.0.2.101",
      replaces: true,
    },
  ],
};

async function severalHosts(page: Page) {
  await page.route("**/api/hosts", (route) => route.fulfill({ json: data }));
  await page.route("**/api/workspaces", async (route) => {
    const response = await route.fetch();
    const { workspaces } = (await response.json()) as { workspaces: Workspace[] };
    await route.fulfill({
      json: {
        workspaces: workspaces.map((workspace) => ({
          ...workspace,
          host:
            [build, away, remote].find((host) => host.workspaces.includes(workspace.name)) ??
            office,
        })),
      },
    });
  });
}

async function expectWorkspaceHeadingsInsideRows(page: Page) {
  const rows = await page.locator(".entry").evaluateAll((entries) =>
    entries.map((entry) => {
      const heading = entry.querySelector(".entry-heading")!;
      const row = entry.getBoundingClientRect();
      const box = heading.getBoundingClientRect();
      return {
        name: heading.textContent,
        width: box.width,
        inside:
          box.left >= row.left &&
          box.right <= row.right &&
          box.top >= row.top &&
          box.bottom <= row.bottom,
      };
    }),
  );
  expect(rows.length).toBeGreaterThan(0);
  for (const row of rows) {
    expect(row.width, `${row.name}: workspace heading width`).toBeGreaterThan(0);
    expect(row.inside, `${row.name}: workspace heading stays within its row`).toBe(true);
  }
}

async function expectHostCardsToFit(page: Page, width: number) {
  const issues = await page.locator(".host-entry").evaluateAll((cards) =>
    cards.flatMap((card) => {
      const bounds = card.getBoundingClientRect();
      const main = card.querySelector(".host-main")!;
      const actions = card.querySelector(":scope > .form-actions")!;
      const outer = actions.getBoundingClientRect();
      const first = main.getBoundingClientRect();
      const overlaps = (a: DOMRect, b: DOMRect) =>
        Math.min(a.right, b.right) - Math.max(a.left, b.left) > 1 &&
        Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top) > 1;
      const issues = overlaps(first, outer) ? ["The details and actions overlap"] : [];
      for (const node of card.querySelectorAll("h3, h4, summary, button, .button")) {
        const box = node.getBoundingClientRect();
        const range = document.createRange();
        range.selectNodeContents(node);
        const text = range.getBoundingClientRect();
        const column = main.contains(node) ? first : outer;
        if (
          box.width < 1 ||
          box.left < bounds.left ||
          box.right > bounds.right ||
          box.left < column.left - 1 ||
          box.right > column.right + 1 ||
          text.width < 1 ||
          text.left < box.left - 1 ||
          text.right > box.right + 1
        ) {
          issues.push(
            `${card.getAttribute("aria-label")}: ${node.textContent?.trim()} exceeds its space`,
          );
        }
      }
      return issues;
    }),
  );
  expect(issues, `Host cards at ${width}px`).toEqual([]);
}

test.beforeEach(async ({ request }) => reset(request));

function holdReply() {
  let release = () => {};
  const promise = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { promise, release };
}

test("one host keeps the workspace list and create form free of host choices", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByRole("list", { name: "Workspaces" })).toBeVisible();
  await expect(page.getByRole("button", { name: "By host" })).toHaveCount(0);
  await page.getByRole("navigation").getByRole("link", { name: "New workspace" }).click();
  await expect(page.getByRole("group", { name: "Host", exact: true })).toHaveCount(0);
  await expect(page.getByRole("group", { name: /^Template/ })).toBeVisible();
  await expect(page.getByRole("radio", { name: /Example backups/ })).toBeChecked();
  await expect(
    page.getByText(/cannot use these choices|These choices are unavailable/),
  ).toHaveCount(0);
  await page.getByRole("link", { name: "Hosts" }).click();
  await expect(page.getByRole("button", { name: "Add a host" })).toBeEnabled();
});

test("groups by host first, remembers By name, and filters by host", async ({ page }) => {
  await severalHosts(page);
  await page.goto("/");
  const byHost = page.getByRole("button", { name: "By host" });
  const byName = page.getByRole("button", { name: "By name" });
  await expect(byHost).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("region", { name: "build", exact: true })).toContainText(
    "410 GB free",
  );
  const remoteRow = page.getByRole("list", { name: "Workspaces on remote" }).getByRole("listitem");
  await expect(remoteRow.getByRole("button", { name: "Start" })).toBeDisabled();
  await expect(remoteRow).toContainText("Last report");
  await byName.click();
  await page.reload();
  await expect(byName).toHaveAttribute("aria-pressed", "true");
  const rows = page.getByRole("list", { name: "Workspaces", exact: true }).getByRole("heading");
  await expect(rows.first()).toHaveText("sample-alpha");
  await expect(rows).toHaveText([
    "sample-alpha",
    "sample-beta",
    "sample-broken",
    "sample-gamma",
    "sample-gone",
    "sample-slow",
  ]);
  const updateRow = page
    .getByRole("list", { name: "Workspaces", exact: true })
    .getByRole("listitem")
    .filter({ hasText: "sample-beta" });
  const connected = page
    .locator(".entry-host .status-label")
    .getByText("Connected", { exact: true });
  for (const width of [721, 820, 1024, 1100, 1280, 1360, 1440, 1920]) {
    await page.setViewportSize({ width, height: 900 });
    const badge = await updateRow.getByText("Needs an update").boundingBox();
    const state = await updateRow.locator(".entry-state").boundingBox();
    expect(badge!.x + badge!.width).toBeLessThan(state!.x);
    const connectedLines = await connected.evaluateAll((labels) =>
      labels.map((label) => {
        const text = document.createRange();
        text.selectNodeContents(label);
        return text.getClientRects().length;
      }),
    );
    expect(connectedLines.length).toBeGreaterThan(0);
    expect(connectedLines, `Connected lines at ${width}px`).toEqual(connectedLines.map(() => 1));
  }
  await page.getByRole("combobox", { name: "Host" }).selectOption("build");
  await expect(rows).toHaveText(["sample-gamma"]);
  await byHost.click();
  await expect(byHost).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("combobox", { name: "Host" })).toHaveCount(0);
});

test("a host link selects its architecture and checks choices again after credentials arrive", async ({
  page,
}) => {
  await severalHosts(page);
  let read = false;
  const checking = holdReply();
  await page.route("**/api/credentials", async (route) => {
    await checking.promise;
    read = true;
    await route.continue();
  });
  await page.route("**/api/templates", async (route) => {
    const response = await route.fetch();
    const { templates } = await response.json();
    await route.fulfill({
      json: {
        templates: templates
          .filter((template: { id: string }) => template.id === "sample-kit")
          .map((template: { id: string }) => ({
            ...template,
            unusableOn: read ? ["build"] : [],
          })),
      },
    });
  });
  await page.goto("/hosts");
  await expect(page.getByRole("link", { name: /Hosts.*2.*waiting for approval/ })).toBeVisible();
  await page
    .getByRole("region", { name: "Approved" })
    .getByRole("listitem", { name: "build" })
    .getByRole("link", { name: "New workspace" })
    .click();
  const hosts = page.getByRole("group", { name: "Host", exact: true });
  await expect(hosts.getByRole("radio", { name: /build.*arm64/ })).toBeChecked();
  await expect(hosts.getByRole("radio", { name: /remote.*Needs an update/ })).toBeDisabled();
  const sample = page
    .getByRole("group", { name: /^Template/ })
    .getByRole("radio", { name: /Sample kit/i });
  await expect(sample).toBeVisible();
  checking.release();
  await expect(sample).toHaveCount(0);
  await expect(page.getByText(/1 template is hidden/)).toBeVisible();
  await expect(page.getByRole("link", { name: "See Templates" })).toBeVisible();
});

for (const [route, text] of [
  ["/templates", "Sample kit"],
  ["/backup-repositories", "Example backups"],
  ["/create", "Sample kit"],
] as const) {
  test(`${route} shows the one-host catalog before the credential check replies`, async ({
    page,
  }) => {
    const checked = holdReply();
    await page.route("**/api/credentials", async (request) => {
      await checked.promise;
      await request.continue();
    });
    try {
      await page.goto(route);
      await expect(page.getByText(text, { exact: true })).toBeVisible({ timeout: 3_000 });
      if (route === "/create") {
        await expect(page.getByRole("button", { name: "Begin interview" })).toBeEnabled();
        await expect(page.getByRole("group", { name: "Host", exact: true })).toHaveCount(0);
      }
    } finally {
      checked.release();
    }
  });
}

test("the single-host create holds its choices across an away report", async ({ page }) => {
  let connected = true;
  await page.clock.install();
  await page.route("**/api/hosts", (route) =>
    route.fulfill({
      json: {
        ...data,
        pending: [],
        hosts: [{ ...office, connected }],
      },
    }),
  );
  await page.goto("/create");
  const template = page.getByRole("radio", { name: /sample kit/i });
  const policy = page.getByRole("checkbox", { name: /^workspace/ });
  const name = page.getByLabel("Workspace name");
  await template.check();
  await policy.check();
  await name.fill("stay");
  connected = false;
  await page.clock.runFor(5_100);
  await expect(page.getByText("office is away. You can continue when it returns.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Begin interview" })).toBeDisabled();
  await expect(template).toBeChecked();
  await expect(policy).toBeChecked();
  await expect(name).toHaveValue("stay");
  connected = true;
  await page.clock.runFor(5_100);
  await expect(page.getByRole("button", { name: "Begin interview" })).toBeEnabled();
  await expect(template).toBeChecked();
  await expect(policy).toBeChecked();
});

test("changing the host keeps usable choices and explains each unavailable choice", async ({
  page,
}) => {
  await severalHosts(page);
  await page.route("**/api/templates", async (route) => {
    const response = await route.fetch();
    const { templates } = (await response.json()) as { templates: Template[] };
    const kit = templates.find((item) => item.id === "sample-kit")!;
    await route.fulfill({
      json: {
        templates: [
          { ...kit, unusableOn: ["build"] },
          { ...kit, id: "both", name: "Shared kit" },
        ],
      },
    });
  });
  await page.route("**/api/backup-repositories", async (route) => {
    const response = await route.fetch();
    const { backupRepositories } = (await response.json()) as {
      backupRepositories: BackupRepository[];
    };
    const backup = backupRepositories[0]!;
    await route.fulfill({
      json: {
        backupRepositories: [
          { ...backup, unusableOn: ["build"] },
          { ...backup, id: "both", name: "Shared backups" },
        ],
      },
    });
  });
  await page.route("**/api/policies", async (route) => {
    const response = await route.fetch();
    const policies = (await response.json()) as Policies;
    await route.fulfill({
      json: {
        ...policies,
        policies: policies.policies.map((item) => ({
          ...item,
          notGrantedOn: item.name === "bob-ssh" ? ["build"] : [],
        })),
      },
    });
  });
  await page.goto("/create");
  const officeOption = page.getByRole("radio", { name: /office.*amd64/ });
  const buildOption = page.getByRole("radio", { name: /build.*arm64/ });
  const example = page.getByRole("radio", { name: /Example backups/i });
  const shared = page.getByRole("radio", { name: /Shared backups/ });
  await buildOption.check();
  await expect(page.getByText(/1 backup repository is hidden/)).toBeVisible();
  await expect(shared).toBeChecked();
  await officeOption.check();
  await expect(shared).not.toBeChecked();
  await expect(example).not.toBeChecked();
  await expect(page.getByText(/cannot use these choices/)).toHaveCount(0);

  await page.getByRole("radio", { name: /Sample kit/i }).check();
  await example.check();
  await page.getByRole("checkbox", { name: /^workspace/ }).check();
  await page.getByRole("checkbox", { name: /^bob-ssh/ }).check();
  await page.getByLabel("Workspace name").fill("carry-me");
  await officeOption.focus();
  await page.keyboard.press("ArrowUp");
  await expect(buildOption).toBeChecked();
  await expect(page.getByText(/Sample kit \(template credential missing\)/)).toContainText(
    "Example backups (backup repository credential missing)",
  );
  await expect(page.getByText(/bob-ssh \(outside the policy grant\)/)).toBeVisible();
  await expect(page.getByText(/1 template is hidden/)).toBeVisible();
  await expect(page.getByText(/1 backup repository is hidden/)).toBeVisible();
  const workspacePolicy = page.getByRole("checkbox", { name: /^workspace/ });
  await expect(workspacePolicy).toBeChecked();
  await workspacePolicy.uncheck();
  await expect(shared).not.toBeChecked();
  await buildOption.focus();
  await page.keyboard.press("ArrowDown");
  await expect(page.getByRole("radio", { name: /Sample kit/i })).toBeChecked();
  await expect(example).toBeChecked();
  await expect(page.getByRole("checkbox", { name: /^bob-ssh/ })).toBeChecked();
  await expect(workspacePolicy).not.toBeChecked();

  await buildOption.check();
  await page.getByRole("radio", { name: /Shared kit/ }).check();
  await page.getByRole("button", { name: "Begin interview" }).click();
  await expect(page.getByText("Choose a backup repository.")).toBeVisible();

  await buildOption.focus();
  await page.keyboard.press("ArrowDown");
  await expect(officeOption).toBeChecked();
  await expect(page.getByRole("radio", { name: /Shared kit/ })).toBeChecked();
  await expect(example).toBeChecked();
  await expect(shared).not.toBeChecked();
  await expect(page.getByRole("checkbox", { name: /^bob-ssh/ })).toBeChecked();
  await expect(page.getByText(/cannot use these choices/)).toHaveCount(0);
  await expect(page.getByLabel("Workspace name")).toHaveValue("carry-me");
  const request = page.waitForRequest(
    (request) => request.url().endsWith("/api/jobs") && request.method() === "POST",
  );
  await page.getByRole("button", { name: "Begin interview" }).click();
  expect((await request).postDataJSON()).toMatchObject({
    host: "office",
    templateId: "both",
    backupRepositoryId: await example.getAttribute("value"),
    policies: expect.arrayContaining(["bob-ssh"]),
  });
});

test("choosing a policy replaces the group's hidden choice", async ({ page }) => {
  await severalHosts(page);
  await page.route("**/api/policies", async (route) => {
    const catalog = (await (await route.fetch()).json()) as Policies;
    await route.fulfill({
      json: {
        ...catalog,
        policies: catalog.policies.map((policy) =>
          policy.name === "bob-ssh" ? { ...policy, notGrantedOn: ["build"] } : policy,
        ),
        settings: {
          ...catalog.settings,
          groups: [{ id: 1, name: "SSH access", mode: "single", policies: ["bob-ssh", "ira-ssh"] }],
        },
      },
    });
  });
  await page.goto("/create?host=office");
  await page.getByRole("radio", { name: "bob-ssh", exact: true }).check();
  await page.getByRole("radio", { name: /Sample kit/ }).check();
  await page.getByLabel("Workspace name").fill("replace-policy");
  await page.getByRole("radio", { name: /build.*arm64/ }).check();
  await expect(page.getByText(/bob-ssh \(outside the policy grant\)/)).toBeVisible();
  await page.getByRole("radio", { name: "ira-ssh", exact: true }).check();
  await page.getByRole("radio", { name: /office.*amd64/ }).check();
  await expect(page.getByRole("radio", { name: "ira-ssh", exact: true })).toBeChecked();
  const request = page.waitForRequest(
    (request) => request.url().endsWith("/api/jobs") && request.method() === "POST",
  );
  await page.getByRole("button", { name: "Begin interview" }).click();
  await expect(page.getByText("Choose exactly one policy in SSH access.")).not.toBeVisible();
  await expect(page.getByText("Question batch 1")).toBeVisible();
  expect((await request).postDataJSON()).toMatchObject({ host: "office", policies: ["ira-ssh"] });
});

test("the workspace register refreshes when an approved host reports new workspaces or reconnects", async ({
  page,
}) => {
  let joining: Host = { ...build, workspaces: [] };
  let returning: Host = { ...remote, updateNeeded: false };
  await page.clock.install();
  await page.route("**/api/hosts", (route) =>
    route.fulfill({
      json: {
        ...data,
        hosts: [office, joining, returning],
      },
    }),
  );
  await page.route("**/api/workspaces", async (route) => {
    const response = await route.fetch();
    const { workspaces } = (await response.json()) as { workspaces: Workspace[] };
    const rows = workspaces.flatMap((workspace) =>
      workspace.name === "sample-gamma"
        ? joining.workspaces.length
          ? [{ ...workspace, host: joining }]
          : []
        : workspace.name === "sample-beta"
          ? [{ ...workspace, host: returning, state: returning.connected ? "stopped" : "running" }]
          : [{ ...workspace, host: office }],
    );
    await route.fulfill({ json: { workspaces: rows } });
  });
  await page.goto("/");
  const buildGroup = page.getByRole("region", { name: "build", exact: true });
  await expect(buildGroup).toContainText("No workspaces on this host.");
  joining = { ...build };
  await page.clock.runFor(5_100);
  await expect(buildGroup.getByRole("heading", { name: "sample-gamma" })).toBeVisible();
  returning = { ...returning, connected: true };
  await page.clock.runFor(5_100);
  const row = page.getByRole("list", { name: "Workspaces on remote" }).getByRole("listitem");
  await expect(row.getByText("Stopped", { exact: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "Start", exact: true })).toBeEnabled();
});

test("the register explains no approved host and an empty alphabetical view", async ({ page }) => {
  let hosts: Host[] = [];
  await page.route("**/api/hosts", (route) => route.fulfill({ json: { ...data, hosts } }));
  await page.route("**/api/workspaces", (route) => route.fulfill({ json: { workspaces: [] } }));
  await page.goto("/");
  await expect(page.getByText("No approved hosts.", { exact: false })).toBeVisible();
  await expect(
    page.getByRole("link", { name: "Go to Hosts (2 waiting for approval)" }),
  ).toBeVisible();
  await expect(page.getByRole("link", { name: "Create the first workspace" })).toHaveCount(0);
  hosts = [office, build];
  await page.reload();
  await page.getByRole("button", { name: "By name" }).click();
  await expect(page.getByText("No workspaces on any host yet.")).toBeVisible();
  await page.reload();
  await expect(page.getByRole("link", { name: "Create the first workspace" })).toBeVisible();
});

test("the first host inventory can be newer than the first workspace list", async ({ page }) => {
  const reply = holdReply();
  let joining = true;
  await page.route("**/api/hosts", async (route) => {
    await reply.promise;
    await route.fulfill({ json: { ...data, hosts: [office, build] } });
  });
  await page.route("**/api/workspaces", async (route) => {
    const response = await route.fetch();
    const { workspaces } = (await response.json()) as { workspaces: Workspace[] };
    await route.fulfill({
      json: {
        workspaces: workspaces.flatMap((workspace) =>
          workspace.name === "sample-gamma"
            ? joining
              ? []
              : [{ ...workspace, host: build }]
            : [{ ...workspace, host: office }],
        ),
      },
    });
  });
  try {
    await page.goto("/");
    await expect(page.getByRole("heading", { name: "sample-alpha" })).toBeVisible();
    await expect(page.getByRole("heading", { name: "sample-gamma" })).toHaveCount(0);
    joining = false;
  } finally {
    reply.release();
  }
  await expect(
    page
      .getByRole("region", { name: "build", exact: true })
      .getByRole("heading", { name: "sample-gamma" }),
  ).toBeVisible();
});

test("the register reports a failed host read, retries, and keeps the filter when opening a job", async ({
  page,
}) => {
  await severalHosts(page);
  await page.route("**/api/jobs", (route) =>
    route.fulfill({
      json: {
        jobs: [
          {
            jobId: "recent-job",
            host: "office",
            workspace: "sample-alpha",
            operation: "start",
            state: "succeeded",
            phase: "",
            createdAt: "2026-12-28T09:00:00Z",
            finishedAt: "2026-12-28T09:01:00Z",
            lastEventId: 1,
            error: null,
            deadline: null,
            limit: null,
            move: null,
          } satisfies Job,
        ],
      },
    }),
  );
  let fail = false;
  await page.route("**/api/hosts", (route) =>
    fail
      ? route.fulfill({ status: 503, json: { error: { kind: "failed", message: "Unavailable" } } })
      : route.fulfill({ json: data }),
  );
  await page.goto("/?host=build");
  await expect(page.getByRole("combobox", { name: "Host" })).toHaveValue("build");
  fail = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByRole("alert")).toHaveText(/Host details may be out of date/);
  fail = false;
  await page.getByRole("button", { name: "Retry hosts" }).click();
  await expect(page.getByRole("button", { name: "Retry hosts" })).toHaveCount(0);
  const recent = page.getByRole("region", { name: "Recent jobs" });
  await expect(recent.getByRole("link").first()).toHaveAttribute("href", /[?&]host=build/);
  await recent.getByRole("link").first().click();
  await expect(page.getByRole("combobox", { name: "Host" })).toHaveValue("build");
});

test("a slow host response is still shown", async ({ page }) => {
  const slow = holdReply();
  await page.clock.install();
  await page.route("**/api/hosts", async (route) => {
    await slow.promise;
    await route.fulfill({ json: data });
  });
  try {
    await page.goto("/hosts");
    await page.clock.runFor(11_000);
    await expect(page.getByText("Reading hosts…")).toBeVisible();
  } finally {
    slow.release();
  }
  await expect(page.getByText("SHA256:sample-spare")).toBeVisible();
});

test("long host names wrap in the create form", async ({ page }) => {
  const name = "a".repeat(121);
  await page.route("**/api/hosts", (route) =>
    route.fulfill({
      json: {
        ...data,
        hosts: [office, { ...build, name }],
      },
    }),
  );
  for (const width of [320, 390]) {
    await page.setViewportSize({ width, height: 840 });
    await page.goto("/create");
    await expect(page.getByText(name, { exact: true })).toBeVisible();
    await expectNoHorizontalScroll(page);
  }
});

test("the alphabetical list marks a joining workspace and an away workspace that never reported", async ({
  page,
}) => {
  const newcomer: Host = {
    ...build,
    takeover: {
      state: "waiting",
      offerId: "new-offer",
      brings: { workspaces: [], templates: [], backupRepositories: [], policySettings: false },
      nameTaken: [],
      confirmed: false,
      lacksCredentials: [],
      problem: null,
    },
  };
  const neverReported = { ...away, reportedAt: null };
  await severalHosts(page);
  await page.route("**/api/hosts", (route) =>
    route.fulfill({
      json: {
        ...data,
        hosts: [office, newcomer, neverReported],
      },
    }),
  );
  await page.route("**/api/workspaces", async (route) => {
    const response = await route.fetch();
    const { workspaces } = (await response.json()) as { workspaces: Workspace[] };
    await route.fulfill({
      json: {
        workspaces: workspaces.map((workspace) => ({
          ...workspace,
          host:
            workspace.name === "sample-gamma"
              ? newcomer
              : workspace.name === "sample-broken"
                ? neverReported
                : office,
        })),
      },
    });
  });
  await page.goto("/");
  await page.getByRole("button", { name: "By name" }).click();
  const rows = page.getByRole("list", { name: "Workspaces", exact: true }).getByRole("listitem");
  const joining = rows.filter({ hasText: "sample-gamma" });
  await expect(joining.getByText("Waiting to join", { exact: true })).toBeVisible();
  await expect(joining.getByRole("button", { name: "Start", exact: true })).toBeDisabled();
  const noReport = rows.filter({ hasText: "sample-broken" });
  await expect(noReport.getByText("No report yet", { exact: true })).toBeVisible();
  await expect(noReport.getByText(/Last report:/)).toHaveCount(0);
});

test("workspace headings fit beside the last report and running job in both views", async ({
  page,
}) => {
  const name = `workspace-${"a".repeat(100)}`;
  const offline = { ...away, workspaces: [name] };
  await page.route("**/api/hosts", (route) =>
    route.fulfill({ json: { ...data, hosts: [offline, build, office, remote] } }),
  );
  await page.route("**/api/workspaces", async (route) => {
    const response = await route.fetch();
    const { workspaces } = (await response.json()) as { workspaces: Workspace[] };
    await route.fulfill({
      json: {
        workspaces: workspaces.map((workspace) =>
          workspace.name === "sample-broken"
            ? {
                ...workspace,
                name,
                host: offline,
                state: "running",
                activeJob: { jobId: "active-rebuild", operation: "rebuild", state: "running" },
                appliedRevision: workspace.selectionRevision,
              }
            : {
                ...workspace,
                host:
                  [build, remote].find((host) => host.workspaces.includes(workspace.name)) ??
                  office,
              },
        ),
      },
    });
  });
  await page.goto("/");
  for (const width of [320, 390, 1100]) {
    await page.setViewportSize({ width, height: 900 });
    for (const view of ["By host", "By name"]) {
      const toggle = page.getByRole("button", { name: view, exact: true });
      await toggle.click();
      await expect(toggle).toHaveAttribute("aria-pressed", "true");
      const row = page.locator(".entry").filter({ hasText: name });
      await expect(row.getByText("Not known", { exact: true })).toBeVisible();
      await expect(row.locator("time")).toHaveAttribute("datetime", offline.reportedAt!);
      await expect(row.getByRole("link", { name: "rebuilding · running" })).toBeVisible();
      await expectWorkspaceHeadingsInsideRows(page);
      await expectNoHorizontalScroll(page);
    }
  }
});

for (const colorScheme of ["light", "dark"] as const) {
  for (const width of [1360, 390]) {
    test(`host views at ${width}px in ${colorScheme}`, async ({ page }) => {
      await severalHosts(page);
      await page.setViewportSize({ width, height: 900 });
      await page.emulateMedia({ colorScheme });
      const suffix = `${width}-${colorScheme}`;
      await page.goto("/hosts");
      await expect(page.getByText("SHA256:sample-spare")).toBeVisible();
      await expectNoHorizontalScroll(page);
      await shot(page, `hosts-${suffix}`);
      await page.getByRole("button", { name: "Add a host" }).click();
      await expect(page.getByText("SHA256:sample-controller", { exact: false })).toBeVisible();
      await expectNoHorizontalScroll(page);
      await shot(page, `hosts-add-${suffix}`);
      await page.getByRole("radio", { name: "Existing Menagerie install" }).check();
      await expect(page.getByText(/Keep the existing/)).toBeVisible();
      await expectNoHorizontalScroll(page);
      await shot(page, `hosts-add-existing-${suffix}`);
      await page.getByRole("navigation").getByRole("link", { name: "Workspaces" }).click();
      await expect(page.getByRole("region", { name: "build", exact: true })).toBeVisible();
      await expectNoHorizontalScroll(page);
      await expectWorkspaceHeadingsInsideRows(page);
      await shot(page, `workspaces-by-host-${suffix}`);
      await page.getByRole("button", { name: "By name" }).click();
      await expectNoHorizontalScroll(page);
      await expectWorkspaceHeadingsInsideRows(page);
      await shot(page, `workspaces-by-name-${suffix}`);
      await page.getByRole("navigation").getByRole("link", { name: "New workspace" }).click();
      await expect(page.getByRole("radio", { name: /build.*arm64/ })).toBeVisible();
      await expect(page.getByText("Choose a host to continue.")).toBeVisible();
      await expectNoHorizontalScroll(page);
      await shot(page, `create-host-${suffix}`);

      await page.unroute("**/api/hosts");
      await page.unroute("**/api/workspaces");
      await page.goto("/");
      await expect(page.getByRole("list", { name: "Workspaces", exact: true })).toBeVisible();
      await expect(page.getByRole("button", { name: "By host" })).toHaveCount(0);
      await expectNoHorizontalScroll(page);
      await expectWorkspaceHeadingsInsideRows(page);
      await shot(page, `workspaces-one-host-${suffix}`);
    });
  }
}

for (const colorScheme of ["light", "dark"] as const) {
  for (const width of [1360, 390]) {
    test(`takeover states at ${width}px in ${colorScheme}`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      await page.emulateMedia({ colorScheme });
      const suffix = `${width}-${colorScheme}`;
      let reported = false;
      await page.route("**/api/hosts", (route) =>
        route.fulfill({
          json: {
            ...data,
            hosts: [
              office,
              {
                ...build,
                reportedAt: reported ? build.reportedAt : "2026-12-28T08:57:00Z",
                nameTaken: ["sample-alpha"],
                takeover: {
                  state: "done",
                  offerId: "build",
                  at: "2026-12-28T08:58:00Z",
                  workspaces: ["sample-gamma"],
                  replaced: [],
                  unfinishedCreates: [],
                  backupRepositories: ["Build backups"],
                  templates: ["Build kit"],
                  policySettings: false,
                  nameTaken: [{ name: "sample-alpha", host: "office" }],
                  kept: [
                    {
                      kind: "template",
                      name: "Workspace kit",
                      message: "It keeps its name. This host called it Sample kit.",
                    },
                  ],
                },
              },
              {
                ...build,
                name: "studio",
                workspaces: [],
                takeover: {
                  state: "waiting",
                  offerId: "studio",
                  brings: {
                    workspaces: ["sample-gamma", "notes"],
                    templates: ["Studio kit"],
                    backupRepositories: ["Studio backups"],
                    policySettings: true,
                  },
                  nameTaken: [{ name: "sample-gamma", host: "build" }],
                  confirmed: false,
                  lacksCredentials: [
                    {
                      kind: "template",
                      name: "Workspace kit",
                      credential: { githubApp: "example-org" },
                    },
                  ],
                  problem: null,
                },
              },
            ],
          },
        }),
      );
      await page.goto("/");
      const joining = page.getByRole("region", { name: "studio", exact: true });
      await expect(joining.getByText(/workspaces will show here once it joins/)).toBeVisible();
      await expectNoHorizontalScroll(page);
      await joining.screenshot({
        path: `evidence/screenshots/workspaces-host-joining-${suffix}.png`,
      });
      await joining.getByRole("link", { name: "See the takeover on Hosts" }).click();
      const waiting = page.getByRole("listitem", { name: "studio" });
      await expect(waiting.getByText("This host brings its policy settings.")).toBeVisible();
      await expect(waiting.getByRole("button", { name: "Take over the rest" })).toBeEnabled();
      await expectNoHorizontalScroll(page);
      await waiting.screenshot({ path: `evidence/screenshots/takeover-waiting-${suffix}.png` });
      const finished = page
        .getByRole("region", { name: "Approved" })
        .getByRole("listitem", { name: "build" });
      const commit = finished.getByRole("button", { name: "Commit sample-alpha" });
      await expect(commit).toBeDisabled();
      await expect(finished.getByText("Waiting for build to report once more.")).toBeVisible();
      await expectNoHorizontalScroll(page);
      await finished.screenshot({
        path: `evidence/screenshots/takeover-report-awaiting-host-${suffix}.png`,
      });

      reported = true;
      await page.reload();
      await finished.getByText(/What came with this host/).click();
      await expect(commit).toBeEnabled();
      await expectNoHorizontalScroll(page);
      await finished.screenshot({ path: `evidence/screenshots/takeover-report-${suffix}.png` });
      if (width === 1360) {
        for (const sample of [320, 360, 720, 768, 820, 860, 900, 1024, 1100, 1920]) {
          await page.setViewportSize({ width: sample, height: 900 });
          await expectNoHorizontalScroll(page);
          await expectHostCardsToFit(page, sample);
          if (sample === 820) {
            await finished.screenshot({
              path: `evidence/screenshots/takeover-report-${sample}-${colorScheme}.png`,
            });
          }
        }
        await page.setViewportSize({ width, height: 900 });
      }
      await finished.getByRole("button", { name: "Remove copy" }).click();
      await expect(finished.getByRole("button", { name: "Delete this copy" })).toBeDisabled();
      await expectNoHorizontalScroll(page);
      await finished.screenshot({ path: `evidence/screenshots/remove-copy-${suffix}.png` });
      await page.route("**/api/jobs", (route) =>
        route.fulfill({
          json: {
            jobs: [
              {
                jobId: "fixture-takeover-commit",
                host: "office",
                operation: "commit",
                workspace: "sample-alpha",
                state: "running",
                createdAt: "2026-12-28T09:10:00Z",
              },
            ],
          },
        }),
      );
      await page.reload();
      await expect(
        finished.getByText(/Commit for sample-alpha on office is underway/),
      ).toBeVisible();
      await expect(finished.getByRole("link", { name: "Show the running job" })).toBeVisible();
      await expect(commit).toHaveCount(0);
      await expectNoHorizontalScroll(page);
      await finished.screenshot({
        path: `evidence/screenshots/takeover-commit-running-${suffix}.png`,
      });
    });
  }
}

for (const colorScheme of ["light", "dark"] as const) {
  for (const width of [1360, 390]) {
    test(`credentials and policy states at ${width}px in ${colorScheme}`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      await page.emulateMedia({ colorScheme });
      const capture = async (stem: string) => {
        await expectNoHorizontalScroll(page);
        await shot(page, `${stem}-${width}-${colorScheme}`);
      };
      let hosts = data.hosts;
      let grant: "full" | "none" = "full";
      let scope = ["build"];
      let unavailable = ["office"];
      await page.route("**/api/hosts", (route) => route.fulfill({ json: { ...data, hosts } }));
      await page.route("**/api/credentials", (route) =>
        route.fulfill({
          json: {
            githubApps: [],
            sshKeys: [],
            unavailableOn: unavailable,
          },
        }),
      );
      await page.route("**/api/templates", async (route) => {
        const response = await route.fetch();
        const { templates } = (await response.json()) as { templates: Template[] };
        await route.fulfill({
          json: {
            templates: templates.map((template, index) =>
              index === 0 ? { ...template, unusableOn: ["build", "office"] } : template,
            ),
          },
        });
      });
      await page.route("**/api/backup-repositories", async (route) => {
        const response = await route.fetch();
        const { backupRepositories } = (await response.json()) as {
          backupRepositories: BackupRepository[];
        };
        const backup = backupRepositories[0]!;
        await route.fulfill({
          json: {
            backupRepositories: [
              { ...backup, unusableOn: ["build", "office"] },
              { ...backup, id: "studio-backups", name: "Studio backups", unusableOn: [] },
            ],
          },
        });
      });
      await page.route("**/api/policies", async (route) => {
        const response = await route.fetch();
        const policies = (await response.json()) as Policies;
        await route.fulfill({
          json: {
            ...policies,
            grant: grant === "none" ? null : policies.grant,
            unavailableOn: unavailable,
            policies: policies.policies.map((policy, index) =>
              index === 0 ? { ...policy, notGrantedOn: scope } : policy,
            ),
          },
        });
      });
      await page.goto("/templates");
      await expect(page.getByText("Missing credential on build.")).toBeVisible();
      await expect(page.getByText("Did not answer the credential check: office.")).toBeVisible();
      await capture("templates-credentials");
      await page.goto("/backup-repositories");
      await expect(page.getByText("Missing credential on build.")).toBeVisible();
      await expect(page.getByText("Did not answer the credential check: office.")).toBeVisible();
      await capture("backups-credentials");
      await page.goto("/create?host=build");
      await expect(page.getByText(/1 template is hidden/)).toBeVisible();
      await expect(page.getByText(/1 backup repository is hidden/)).toBeVisible();
      await capture("create-host-selected");
      await page.goto("/create?host=office");
      await expect(page.getByText("office did not answer the credential check.")).toBeVisible();
      await expect(page.getByRole("radio", { name: /Sample kit/ })).toBeVisible();
      await capture("create-host-unanswered");
      await page.getByRole("radio", { name: /Sample kit/ }).check();
      await page.getByRole("radio", { name: /Example backups/ }).check();
      await page.getByRole("radio", { name: /build.*arm64/ }).check();
      await expect(page.getByText(/build cannot use these choices/)).toContainText(
        "Example backups (backup repository credential missing)",
      );
      await expect(page.getByRole("radio", { name: /Studio backups/ })).not.toBeChecked();
      await capture("create-host-choices-unavailable");
      await page.goto("/create?host=away");
      await expect(page.getByText("away is away. You can continue when it returns.")).toBeVisible();
      await expect(page.getByRole("button", { name: "Begin interview" })).toBeDisabled();
      await capture("create-host-away");
      await page.goto("/policies");
      await expect(page.getByText("Did not answer the policy check: office.")).toBeVisible();
      await expect(page.getByText("Outside grant on build.", { exact: true })).toBeVisible();
      await capture("policies-unanswered");
      grant = "none";
      unavailable = [];
      scope = [];
      hosts = [away, remote];
      await page.reload();
      await expect(page.getByText(/All hosts are away/)).toBeVisible();
      await capture("policies-hosts-away");
      hosts = [office];
      await page.reload();
      const instruction = page.getByText("provisioning.wyrwood", { exact: true });
      await expect(instruction).toBeVisible();
      await expect(instruction.locator("..")).toHaveText(
        "Configure provisioning.wyrwood to manage policies.",
      );
      await expect(page.getByRole("button", { name: "Reload policies" })).toHaveCount(0);
      await capture("policies-no-grant");
      hosts = [office, build, away];
      await page.reload();
      await expect(instruction.locator("..")).toHaveText(
        "Configure provisioning.wyrwood on office, build to manage policies.",
      );
      await capture("policies-no-grant-several");
    });
  }
}

test("policies says when all hosts are away", async ({ page }) => {
  await page.route("**/api/hosts", (route) =>
    route.fulfill({ json: { ...data, hosts: [away, remote] } }),
  );
  await page.route("**/api/policies", async (route) => {
    const response = await route.fetch();
    const policies = await response.json();
    await route.fulfill({ json: { ...policies, grant: null } });
  });
  await page.goto("/policies");
  await expect(page.getByText("All hosts are away.", { exact: false })).toBeVisible();
  await expect(page.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
});

test("the create form offers a new choice after the chosen host is removed", async ({ page }) => {
  let hosts = [office, build];
  await page.clock.install();
  await page.route("**/api/hosts", (route) => route.fulfill({ json: { ...data, hosts } }));
  await page.goto("/create");
  await page.getByRole("radio", { name: /build.*arm64/ }).check();
  await page.getByLabel("Workspace name").fill("keep-my-name");
  hosts = [office];
  await page.clock.runFor(5_100);
  await expect(page.getByText(/build is no longer approved/)).toBeVisible();
  await page.getByRole("link", { name: "Choose a host" }).click();
  await expect(page.getByText(/build is no longer approved/)).toHaveCount(0);
  await expect(page.getByLabel("Workspace name")).toHaveValue("keep-my-name");
  await expect(page.getByRole("button", { name: "Begin interview" })).toBeEnabled();
});

test("discovering several hosts keeps focus and work already started", async ({ page }) => {
  const hosts = holdReply();
  await page.route("**/api/hosts", async (route) => {
    await hosts.promise;
    await route.fulfill({ json: data });
  });
  await page.goto("/create");
  const name = page.getByLabel("Workspace name");
  await name.fill("already-typed");
  hosts.release();
  await expect(page.getByRole("radio", { name: /office.*amd64/ })).toBeVisible();
  await expect(name).toBeFocused();
  await expect(name).toHaveValue("already-typed");
  await expect(page.getByRole("button", { name: "Begin interview" })).toBeDisabled();
});

test("checks the selected host's current policies and credentials after it reconnects", async ({
  page,
}) => {
  let online = false;
  let missing = true;
  await page.clock.install();
  await page.route("**/api/hosts", (route) =>
    route.fulfill({ json: { ...data, hosts: [office, { ...build, connected: online }] } }),
  );
  await page.route("**/api/policies", async (route) => {
    const catalog = (await (await route.fetch()).json()) as Policies;
    await route.fulfill({
      json: {
        ...catalog,
        unavailableOn: online ? [] : ["build"],
        policies: catalog.policies.map((item) => ({
          ...item,
          notGrantedOn: online && item.name === "bob-ssh" ? ["build"] : [],
        })),
      },
    });
  });
  await page.route("**/api/credentials", async (route) => {
    const catalog = await (await route.fetch()).json();
    if (online) missing = false;
    await route.fulfill({ json: { ...catalog, unavailableOn: online ? [] : ["build"] } });
  });
  await page.route("**/api/templates", async (route) => {
    const unavailable = !missing;
    const { templates } = (await (await route.fetch()).json()) as { templates: Template[] };
    await route.fulfill({
      json: {
        templates: templates.map((item) => ({
          ...item,
          unusableOn: item.id === "sample-kit" && unavailable ? ["build"] : [],
        })),
      },
    });
  });
  await page.goto("/create?host=build");
  await expect(page.getByText("build did not answer the credential check.")).toBeVisible();
  await expect(page.getByText("build did not answer the policy check.")).toBeVisible();
  const template = page.getByRole("radio", { name: /Sample kit/ });
  await expect(template).toBeVisible();
  online = true;
  await page.clock.runFor(5_100);
  await expect(page.getByText("build did not answer the credential check.")).toHaveCount(0);
  await expect(page.getByText("build did not answer the policy check.")).toHaveCount(0);
  await expect(template).toHaveCount(0);
  await expect(page.getByRole("checkbox", { name: "bob-ssh" })).toHaveCount(0);
});

test("choosing a host with missing answers checks its catalogs again", async ({ page }) => {
  await severalHosts(page);
  let credentialsReads = 0;
  let policiesReads = 0;
  await page.route("**/api/credentials", async (route) => {
    const catalog = await (await route.fetch()).json();
    await route.fulfill({
      json: { ...catalog, unavailableOn: ++credentialsReads === 1 ? ["build"] : [] },
    });
  });
  await page.route("**/api/policies", async (route) => {
    const catalog = await (await route.fetch()).json();
    await route.fulfill({
      json: { ...catalog, unavailableOn: ++policiesReads === 1 ? ["build"] : [] },
    });
  });
  await page.goto("/create?host=office");
  await expect(page.getByRole("radio", { name: /Sample kit/ })).toBeVisible();
  await expect.poll(() => [credentialsReads, policiesReads]).toEqual([1, 1]);
  await page.getByRole("radio", { name: /build.*arm64/ }).check();
  await expect.poll(() => [credentialsReads, policiesReads]).toEqual([2, 2]);
  await expect(page.getByText(/build did not answer/)).toHaveCount(0);
});

test("choosing a returned host that had no check when create opened rereads its choices", async ({
  page,
}) => {
  let online = false;
  let policiesReads = 0;
  let credentialsReads = 0;
  await page.clock.install();
  await page.route("**/api/hosts", (route) =>
    route.fulfill({ json: { ...data, hosts: [office, { ...build, connected: online }] } }),
  );
  await page.route("**/api/policies", async (route) => {
    policiesReads++;
    const catalog = (await (await route.fetch()).json()) as Policies;
    await route.fulfill({ json: { ...catalog, unavailableOn: [] } });
  });
  await page.route("**/api/credentials", async (route) => {
    credentialsReads++;
    const catalog = await (await route.fetch()).json();
    await route.fulfill({ json: { ...catalog, unavailableOn: [] } });
  });
  await page.goto("/create");
  const returning = page.getByRole("radio", { name: /build.*arm64/ });
  await expect(returning).toBeDisabled();
  await expect.poll(() => [policiesReads, credentialsReads]).toEqual([1, 1]);
  online = true;
  await page.clock.runFor(5_100);
  await expect(returning).toBeEnabled();
  expect([policiesReads, credentialsReads]).toEqual([1, 1]);
  await returning.check();
  await expect.poll(() => [policiesReads, credentialsReads]).toEqual([2, 2]);
});

for (const [screen, optional] of [
  ["/templates", "Sample kit"],
  ["/backup-repositories", "Example backups"],
  ["/create?host=build", "Sample kit"],
] as const) {
  test(`credential retry keeps the catalog and focus on ${screen}`, async ({ page }) => {
    await severalHosts(page);
    let pending = false;
    const replies = holdReply();
    await page.route("**/api/credentials", async (route) => {
      const catalog = await (await route.fetch()).json();
      if (pending) await replies.promise;
      await route.fulfill({ json: { ...catalog, unavailableOn: pending ? [] : ["build"] } });
    });
    await page.goto(screen);
    const check = page.getByRole("button", { name: "Check again" });
    const item = screen.startsWith("/create")
      ? page.getByRole("radio", { name: new RegExp(optional) })
      : page.getByRole("heading", { name: optional, exact: true });
    await expect(item).toBeVisible();
    await check.focus();
    pending = true;
    await page.keyboard.press("Enter");
    const checking = page.getByRole("button", { name: "Checking credentials…" });
    await expect(checking).toBeFocused();
    await expect(checking).toBeDisabled();
    await expect(item).toBeVisible();
    await expect(page.getByText(/did not answer the credential check/i)).toBeVisible();
    replies.release();
    await expect(check).toBeFocused();
    await expect(page.getByText(/did not answer the credential check/i)).toHaveCount(0);
    await expect(item).toBeVisible();
  });
}

test("an approval announces success without interrupting the host name being typed", async ({
  page,
}) => {
  const reply = holdReply();
  let pending = [data.pending[0]!];
  await page.route("**/api/hosts", (route) => route.fulfill({ json: { ...data, pending } }));
  await page.route("**/api/hosts/spare/approvals", async (route) => {
    await reply.promise;
    pending = [];
    await route.fulfill({ status: 204 });
  });
  await page.goto("/hosts");
  await page.getByRole("button", { name: "Approve host" }).click();
  await page.getByRole("button", { name: "Add a host" }).click();
  const name = page.getByLabel("Host name (optional)");
  await name.fill("new");
  reply.release();
  await expect(page.getByText("Approved the key for spare.")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Waiting for approval" })).toHaveCount(0);
  await expect(name).toBeFocused();
  await name.press("End");
  await name.pressSequentially("-office");
  await expect(name).toHaveValue("new-office");
});

test("holding Enter while acknowledging new names does not confirm the takeover", async ({
  page,
}) => {
  let names = [{ name: "shared", host: "office" }];
  await page.clock.install();
  await page.route("**/api/hosts", (route) =>
    route.fulfill({
      json: {
        ...data,
        pending: [],
        hosts: [
          office,
          {
            ...build,
            takeover: {
              state: "waiting",
              offerId: "build",
              brings: {
                workspaces: ["notes"],
                templates: [],
                backupRepositories: [],
                policySettings: false,
              },
              nameTaken: names,
              confirmed: false,
              lacksCredentials: [],
              problem: null,
            },
          },
        ],
      },
    }),
  );
  const reply = holdReply();
  await page.route("**/api/hosts/build/takeover", async (route) => {
    await reply.promise;
    await route.fulfill({ status: 204 });
  });
  await page.goto("/hosts");
  const confirm = page.getByRole("button", { name: "Take over the rest" });
  await expect(confirm).toBeEnabled();
  names = [...names, { name: "extra", host: "office" }];
  await page.clock.runFor(5_100);
  const acknowledge = page.getByRole("button", { name: "I’ve read the updated list" });
  await expect(acknowledge).toBeVisible();
  await acknowledge.focus();
  await page.keyboard.down("Enter");
  await expect(confirm).toBeFocused();
  await page.keyboard.down("Enter");
  await page.keyboard.down("Enter");
  await page.keyboard.up("Enter");
  await expect(confirm).toBeEnabled();
  const request = page.waitForRequest("**/api/hosts/build/takeover");
  await page.keyboard.press("Enter");
  expect((await request).postDataJSON()).toEqual({
    offerId: "build",
    nameTaken: ["shared", "extra"],
  });
  reply.release();
});

test("a host poll that never answers times out so later polls can finish", async ({ page }) => {
  await page.clock.install();
  let reads = 0;
  let stalled = true;
  const reply = holdReply();
  await page.route("**/api/hosts", async (route) => {
    if (++reads === 2) await reply.promise;
    await route
      .fulfill({ json: { ...data, pending: stalled ? data.pending : [] } })
      .catch(() => {});
  });
  await page.goto("/hosts");
  await expect(page.getByText("SHA256:sample-spare")).toBeVisible();
  await page.clock.runFor(5_100);
  await expect.poll(() => reads).toBe(2);
  await page.clock.runFor(15_100);
  await expect(page.getByText("Hosts did not answer. Try again.")).toBeVisible();
  stalled = false;
  await page.clock.runFor(5_100);
  await expect(page.getByText("SHA256:sample-spare")).toHaveCount(0);
  await expect(page.getByText("Hosts did not answer. Try again.")).toHaveCount(0);
  reply.release();
});

test("a policy retry keeps the last choices and focus until new policies arrive", async ({
  page,
}) => {
  await severalHosts(page);
  let retrying = false;
  const reply = holdReply();
  await page.route("**/api/policies", async (route) => {
    const previous = await (await route.fetch()).json();
    if (retrying) await reply.promise;
    await route.fulfill({ json: { ...previous, unavailableOn: retrying ? [] : ["build"] } });
  });
  await page.goto("/create?host=build");
  const policy = page.getByRole("checkbox", { name: "bob-ssh" });
  await policy.check();
  const retry = page.getByRole("button", { name: "Retry policies" });
  await retry.focus();
  retrying = true;
  await page.keyboard.press("Enter");
  await expect(page.getByRole("button", { name: "Checking policies…" })).toBeFocused();
  await expect(page.getByText("build did not answer the policy check.")).toBeVisible();
  await expect(policy).toBeChecked();
  reply.release();
  await expect(retry).toBeFocused();
  await expect(page.getByText("build did not answer the policy check.")).toHaveCount(0);
  await expect(policy).toBeChecked();
});

test("a fresh host list corrects Not known after a short break between polls", async ({ page }) => {
  let workspaceReadable = false;
  await page.clock.install();
  await severalHosts(page);
  await page.route("**/api/workspaces", async (route) => {
    const { workspaces } = (await (await route.fetch()).json()) as { workspaces: Workspace[] };
    await route.fulfill({
      json: {
        workspaces: workspaces.map((workspace) => ({
          ...workspace,
          host:
            workspace.name === "sample-gamma" ? { ...build, connected: workspaceReadable } : office,
        })),
      },
    });
  });
  await page.goto("/");
  const row = page.getByRole("list", { name: "Workspaces on build" }).getByRole("listitem");
  await expect(row.getByText("Not known")).toBeVisible();
  workspaceReadable = true;
  await page.clock.runFor(5_100);
  await expect(row.getByText("Not known")).toHaveCount(0);
  await expect(row.getByRole("button", { name: "Start" })).toBeEnabled();
});
