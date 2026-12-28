import { expect, test, type Page } from "@playwright/test";
import type { Hosts, Job, Workspace } from "../../src/api/types.ts";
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

test("approves the fingerprint, takes over, creates on that host and removes its copy", async ({
  page,
}) => {
  test.skip(info.review, "The review rig keeps its scenarios available");
  await signInFromLink(page, signInLink, site, "/hosts");
  const incoming = hostRow(page, info.joining);
  await expect(incoming.getByText(info.fingerprint, { exact: true })).toBeVisible();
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
});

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
