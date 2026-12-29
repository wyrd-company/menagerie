import { mkdir } from "node:fs/promises";
import { join } from "node:path";
import type { Browser, Locator, Page } from "@playwright/test";

const viewport = { width: 1280, height: 800 };

export async function recordHostDocs(browser: Browser, signedIn: Page, site: string) {
  const output = process.env.MENAGERIE_HOSTS_DOC_OUTPUT;
  if (!output) return null;

  const frames = join(output, "frames");
  await mkdir(frames, { recursive: true });
  const context = await browser.newContext({
    baseURL: site,
    colorScheme: "light",
    viewport,
    storageState: await signedIn.context().storageState(),
    recordVideo: { dir: join(output, "video"), size: viewport },
  });
  // The pending address is a disposable Docker address. Show an example
  // address instead, and keep temporary service URLs in the console out of
  // the recording. Authentication happens before this context records.
  await context.addInitScript(() => {
    document.addEventListener("DOMContentLoaded", () => {
      const style = document.createElement("style");
      style.textContent = `
        .host-entry.is-waiting .host-main > p.muted {
          position: relative;
          visibility: hidden;
        }
        .host-entry.is-waiting .host-main > p.muted::after {
          content: "Asked from 192.0.2.10";
          position: absolute;
          inset: 0 auto auto 0;
          visibility: visible;
          white-space: nowrap;
        }
        .tape { display: none }
      `;
      document.head.append(style);
    });
  });
  const page = await context.newPage();
  await page.goto("/hosts");
  return {
    page,
    async shot(name: string, target: Locator | Page = page) {
      await target.screenshot({ path: join(frames, name + ".png"), animations: "disabled" });
      await new Promise((resolve) => setTimeout(resolve, 1250));
    },
    close: () => context.close(),
  };
}
