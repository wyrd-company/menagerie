import type { Page } from "@playwright/test";

/** Signs a Pocket ID user in through its one-time link, then opens Menagerie and consents. */
export async function signInFromLink(page: Page, link: string, site: string, target = "/") {
  await page.goto(link);
  // Pocket ID fills the code from the link and waits for confirmation.
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  const signedIn = page.waitForURL(
    (u) => !u.pathname.startsWith("/lc/") && !u.pathname.startsWith("/login"),
  );
  const staySignedIn = page.getByRole("button", { name: "Stay signed in", exact: true });
  // Pocket ID prompts only when this browser has no saved choice.
  if (await Promise.race([staySignedIn.waitFor().then(() => true), signedIn.then(() => false)])) {
    await staySignedIn.click();
  }
  await signedIn;
  await page.goto(new URL(target, site).href);
  if (new URL(page.url()).pathname === "/interaction") {
    await page.getByRole("button", { name: /^Continue to / }).click();
    await page.waitForURL((u) => u.origin === new URL(site).origin);
  }
}
