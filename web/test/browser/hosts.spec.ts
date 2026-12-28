import { expect, test, type Page } from "@playwright/test";
import type { Host, Hosts, Workspace } from "../../src/api/types.ts";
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

test.beforeEach(async ({ request }) => reset(request));

test("one host keeps the workspace list and create form free of host choices", async ({ page }) => {
  await page.goto("/");
  await expect(page.getByRole("list", { name: "Workspaces" })).toBeVisible();
  await expect(page.getByRole("button", { name: "By host" })).toHaveCount(0);
  await page.getByRole("navigation").getByRole("link", { name: "New workspace" }).click();
  await expect(page.getByRole("group", { name: "Host", exact: true })).toHaveCount(0);
  await expect(page.getByRole("group", { name: /^Template/ })).toBeVisible();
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
  await page.getByRole("combobox", { name: "Host" }).selectOption("build");
  await expect(rows).toHaveText(["sample-gamma"]);
  await byHost.click();
  await expect(byHost).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("combobox", { name: "Host" })).toHaveCount(0);
});

test("a host link selects its architecture and waits for credentials before showing choices", async ({
  page,
}) => {
  await severalHosts(page);
  let read = false;
  await page.route("**/api/credentials", async (route) => {
    read = true;
    await route.continue();
  });
  await page.route("**/api/templates", async (route) => {
    expect(read).toBe(true);
    const response = await route.fetch();
    const { templates } = await response.json();
    await route.fulfill({
      json: {
        templates: templates.map((template: { id: string }) => ({
          ...template,
          unusableOn: template.id === "sample-kit" ? ["build"] : [],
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
  await expect(
    page.getByRole("group", { name: /^Template/ }).getByRole("radio", { name: /Sample kit/i }),
  ).toHaveCount(0);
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
      await page.getByRole("navigation").getByRole("link", { name: "Workspaces" }).click();
      await expect(page.getByRole("region", { name: "build", exact: true })).toBeVisible();
      await expectNoHorizontalScroll(page);
      await shot(page, `workspaces-by-host-${suffix}`);
      await page.getByRole("button", { name: "By name" }).click();
      await expectNoHorizontalScroll(page);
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
      await finished.getByText(/What came with this host/).click();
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
      await finished.getByRole("button", { name: "Remove copy" }).click();
      await expect(finished.getByRole("button", { name: "Delete this copy" })).toBeDisabled();
      await expectNoHorizontalScroll(page);
      await finished.screenshot({ path: `evidence/screenshots/remove-copy-${suffix}.png` });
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
