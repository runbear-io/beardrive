import { test, expect } from "@playwright/test";

/* The Mac app with its hub unreachable. UX round 2 (all three reviewers):
   a cold load or reload while the hub hung showed a blank "Loading…" window
   for the proxy's 10 s timeout, then rendered without Edit or Share — on a
   file that is right here on this Mac. The projects are local; only the
   org list and the account's hub permission come from the hub, so neither
   may hold the window, and the last known permission stands in. */

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test("a hung hub neither blanks the window nor hides Edit on a local file", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  await expect(page.locator("#edit-btn")).toBeVisible();

  // The hub goes quiet: its proxied reads never answer.
  await page.route(/\/api\/orgs(\?|$)/, () => {});
  await page.route((u) => u.pathname === `/api/p/${HUB_ID}/permissions`, () => {});
  await page.reload();

  await expect(page.locator("h1")).toContainText("Wiki-local", { timeout: 4000 });
  await expect(page.locator("#edit-btn")).toBeVisible({ timeout: 4000 });
});
