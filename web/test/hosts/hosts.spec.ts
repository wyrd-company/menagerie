import { expect, test, type Page } from "@playwright/test";
import type { Hosts, Job, Workspace } from "../../src/api/types.ts";
import { recordHostDocs } from "./docs.ts";
import { signInFromLink } from "../integrated/signIn.ts";

const site = process.env.MENAGERIE_HOSTS_BROWSER_SITE!;
const signInLink = process.env.MENAGERIE_HOSTS_BROWSER_SIGN_IN!;
const info = JSON.parse(process.env.MENAGERIE_HOSTS_BROWSER_INFO!) as {
  joining: string;
  keeping: string;
  fingerprint: string;
  review: boolean;
};

const hostRow = (page: Page, host: string) =>
  page.getByRole("listitem", { name: host, exact: true });
const console_ = (page: Page) => page.getByRole("region", { name: /^(Job console|Create job)$/ });
const newWorkspace = (page: Page) =>
  page.getByRole("navigation").getByRole("link", { name: "New workspace" });
const hostsLink = (page: Page) =>
  page.getByRole("navigation").getByRole("link", { name: /^Hosts/ });

async function finished(page: Page, heading: RegExp) {
  await expect(console_(page).getByRole("heading", { level: 2 })).toHaveText(heading);
  await expect(console_(page).locator(".outcome")).toContainText("Completed.", {
    timeout: 120_000,
  });
}

test("approves the fingerprint, takes over, creates on that host, removes its copy and moves a workspace", async ({
  page,
  browser,
}) => {
  test.skip(info.review, "The review rig keeps its scenarios available");
  await signInFromLink(page, signInLink, site, "/hosts");
  const docs = await recordHostDocs(browser, page, site);
  try {
    await exerciseHostFlow(docs?.page ?? page, docs);
  } finally {
    await docs?.close();
  }
  // The animation has ended. The images of a move are taken here.
  await page.goto("/hosts");
  await exerciseMove(page, docs);
});

async function exerciseHostFlow(page: Page, docs: Awaited<ReturnType<typeof recordHostDocs>>) {
  if (docs) {
    await page.getByRole("button", { name: "Add a host" }).click();
    const setup = page.getByRole("region", { name: "Add a host" });
    await setup.getByRole("textbox", { name: "Host name (optional)" }).fill(info.joining);
    await expect(setup.getByRole("radio", { name: "New machine" })).toBeChecked();
    const { controllerHostKey } = (await (await page.request.get("/api/hosts")).json()) as Hosts;
    const config = setup.locator("pre");
    await expect(config).toContainText(controllerHostKey);
    await expect(config).toContainText("workspace-root:");
    await expect(config).toContainText("wyrwood-directory:");
    await docs.shot("hosts-add", setup);
    await setup.getByRole("radio", { name: "Existing Menagerie install" }).check();
    await expect(config).toContainText(controllerHostKey);
    await expect(config).not.toContainText("workspace-root:");
    await expect(config).not.toContainText("wyrwood-directory:");
    await docs.shot("hosts-add-existing", setup);
    await page.getByRole("button", { name: "Close setup" }).click();
  }
  const incoming = hostRow(page, info.joining);
  await expect(incoming.getByText(info.fingerprint, { exact: true })).toBeVisible();
  await docs?.shot("hosts-approval", incoming);
  const approval = page.waitForRequest(
    (request) =>
      request.method() === "POST" && request.url().endsWith(`/api/hosts/${info.joining}/approvals`),
  );
  await incoming.getByRole("button", { name: "Approve host" }).click();
  expect((await approval).postDataJSON()).toEqual({ fingerprint: info.fingerprint });
  const takeover = incoming.getByRole("button", { name: "Take over the rest" });
  await expect(takeover).toBeEnabled({ timeout: 90_000 });
  await expect(incoming).toContainText("shared");
  await expect(incoming).toContainText(info.keeping);
  await docs?.shot("hosts-takeover", incoming);
  const confirmation = page.waitForRequest(
    (request) =>
      request.method() === "POST" && request.url().endsWith(`/api/hosts/${info.joining}/takeover`),
  );
  await takeover.click();
  expect((await confirmation).postDataJSON()).toMatchObject({ nameTaken: ["shared"] });
  const report = incoming.getByText(/What came with this host/);
  await expect(report).toBeVisible({ timeout: 90_000 });
  await expect(incoming.locator("details")).not.toHaveAttribute("open");
  const commit = incoming.getByRole("button", { name: "Commit shared", exact: true });
  await expect(commit).toBeEnabled({ timeout: 90_000 });
  if (docs) {
    await report.click();
    await docs.shot("hosts-followup", incoming);
    await report.click();

    await page.getByRole("navigation").getByRole("link", { name: "Workspaces" }).click();
    await expect(page.getByRole("button", { name: "By host" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    await expect(page.getByRole("heading", { name: "orchard", exact: true })).toBeVisible();
    await docs.shot("workspaces-by-host");
    await page.getByRole("button", { name: "By name" }).click();
    await expect(page.getByRole("combobox", { name: "Host" })).toBeVisible();
    await newWorkspace(page).click();
    await expect(page.getByText("Choose a host to continue.")).toBeVisible();
    await docs.shot(
      "workspace-choose-host",
      page.getByRole("region", { name: "New workspace", exact: true }),
    );
    await hostsLink(page).click();
  }

  await incoming.getByRole("link", { name: "New workspace", exact: true }).click();
  await expect(page.getByRole("radio", { name: new RegExp(info.joining) })).toBeChecked();
  await page.getByRole("radio", { name: /Workspace kit/ }).check();
  await page.getByLabel("Workspace name").fill("browser-workspace");
  const workspacePolicy = page.getByRole("checkbox", { name: /^sample-workspace/ });
  if (await workspacePolicy.isEnabled()) await workspacePolicy.check();
  const reach = page.getByRole("group", { name: /^Reach/ });
  if (await reach.count()) await reach.getByRole("checkbox", { name: "bob-ssh" }).check();
  const creation = page.waitForRequest(
    (request) => request.method() === "POST" && request.url().endsWith("/api/jobs"),
  );
  await page.getByRole("button", { name: "Begin interview" }).click();
  expect((await creation).postDataJSON()).toMatchObject({
    operation: "create",
    host: info.joining,
    workspace: "browser-workspace",
  });
  await page.getByLabel(/^Label/).fill("Browser workspace");
  await page.getByRole("button", { name: "Send answers" }).click();
  await finished(page, /Create browser-workspace/);

  await hostsLink(page).click();
  await incoming.getByRole("button", { name: "Commit shared", exact: true }).click();
  await finished(page, /Commit shared/);
  const jobId = new URL(page.url()).searchParams.get("job");
  const job = (await (await page.request.get(`/api/jobs/${jobId}`)).json()) as Job;
  expect(job).toMatchObject({ operation: "commit", workspace: "shared", host: info.keeping });

  await hostsLink(page).click();
  await expect(incoming.getByRole("button", { name: "Remove copy" })).toBeEnabled();
  await expect(incoming.getByRole("button", { name: "Commit shared", exact: true })).toHaveCount(0);
  await incoming.getByRole("button", { name: "Remove copy" }).click();
  await incoming.getByRole("textbox", { name: "Type the folder name" }).fill("shared");
  await docs?.shot("hosts-remove-copy", incoming);
  const removal = page.waitForRequest(
    (request) => request.method() === "POST" && request.url().endsWith("/api/jobs"),
  );
  await incoming.getByRole("button", { name: "Delete this copy" }).click();
  expect((await removal).postDataJSON()).toMatchObject({
    operation: "remove-copy",
    host: info.joining,
    workspace: "shared",
  });
  await finished(page, /Remove copy.*shared/);
  await expect
    .poll(async () => {
      const { hosts } = (await (await page.request.get("/api/hosts")).json()) as Hosts;
      return hosts.find((host) => host.name === info.joining)?.nameTaken;
    })
    .toEqual([]);
  const { workspaces } = (await (await page.request.get("/api/workspaces")).json()) as {
    workspaces: Workspace[];
  };
  expect(workspaces).toEqual(
    expect.arrayContaining([
      expect.objectContaining({
        name: "shared",
        host: expect.objectContaining({ name: info.keeping }),
      }),
      expect.objectContaining({
        name: "browser-workspace",
        host: expect.objectContaining({ name: info.joining }),
      }),
    ]),
  );
}

/** Moves the workspace to the other host and removes the copy that stays. */
async function exerciseMove(page: Page, docs: Awaited<ReturnType<typeof recordHostDocs>>) {
  const name = "browser-workspace";
  await page.getByRole("navigation").getByRole("link", { name: "Workspaces" }).click();
  const actions = page.getByRole("group", { name: `Actions for ${name}`, exact: true });
  await actions.getByRole("link", { name: "Move to another host" }).click();
  await page.getByRole("radio", { name: new RegExp(info.keeping) }).check();
  const move = page.getByRole("button", { name: "Move workspace" });
  await expect(move).toBeEnabled({ timeout: 60_000 });
  await docs?.shot("move-plan", page.getByRole("region", { name: `Move ${name} to another host` }));
  await move.click();
  await expect(page.getByRole("button", { name: "Cancel move" })).toBeVisible();
  await docs?.shot("move-running", page.getByRole("group", { name: `Move of ${name}` }).first());
  await expect(page.locator(".outcome")).toContainText("Completed.", { timeout: 240_000 });

  await hostsLink(page).click();
  const left = hostRow(page, info.joining).getByRole("listitem", {
    name: `Old copy of ${name} on ${info.joining}`,
  });
  await left.getByRole("button", { name: "Remove copy" }).click();
  await left.getByRole("textbox", { name: "Type the workspace's name" }).fill(name);
  await left.getByRole("button", { name: "Delete this copy" }).click();
  await finished(page, new RegExp(`Remove copy.*${name}`));
  await expect
    .poll(async () => {
      const { hosts } = (await (await page.request.get("/api/hosts")).json()) as Hosts;
      const on = hosts.find((host) => host.workspaces.includes(name))?.name;
      return { on, copies: hosts.flatMap((host) => host.copies) };
    })
    .toEqual({ on: info.keeping, copies: [] });
}

test("checks the review rig through its browser-facing sign-in link", async ({ page }) => {
  test.skip(!info.review, "Only the review rig holds all these states");
  await signInFromLink(page, signInLink, site, "/hosts");
  await expect(page.getByRole("heading", { name: "Hosts", level: 1 })).toBeVisible();
  await expect(page.getByText(info.fingerprint, { exact: true })).toBeVisible();
  await expect(
    hostRow(page, info.joining).getByRole("button", { name: "Take over the rest" }),
  ).toBeEnabled();
  await expect(hostRow(page, info.keeping).getByText(/What came with this host/)).toBeVisible();
  await expect(page.getByText("Away", { exact: true })).toBeVisible();
  await page.getByRole("navigation").getByRole("link", { name: "Workspaces" }).click();
  await expect(page.getByRole("button", { name: "By host" })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  await expect(page.getByRole("heading", { name: "shared", exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "meadow", exact: true })).toBeVisible();
  await newWorkspace(page).click();
  await expect(page.getByRole("radio", { name: new RegExp(info.keeping) })).toBeEnabled();
});
