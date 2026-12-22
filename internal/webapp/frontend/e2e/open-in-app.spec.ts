import { test, expect } from "@playwright/test";
import type { Page } from "@playwright/test";
import { login, wikiId, openProjectMenu } from "./helpers";

// "Open in BearDrive" on the hub's file and folder pages, and the per-user
// "Always open in the app" setting (lib/openInApp.ts). The Mac app side is
// desktop-deeplink.spec.ts.

// Records every beardrive:// hand-off instead of leaving the page to the OS.
async function recordHandoffs(page: Page) {
  await page.addInitScript(() => {
    const w = window as unknown as { __handoffs: string[] };
    w.__handoffs = [];
    const click = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
      if (this.href.startsWith("beardrive:")) w.__handoffs.push(this.href);
      else click.call(this);
    };
  });
}
const handoffs = (page: Page) => page.evaluate(() => (window as unknown as { __handoffs: string[] }).__handoffs);

// The hub has seen this account's Mac app (devices.go HasApp).
async function appSeen(page: Page) {
  await page.route("**/api/config", async (r) => {
    const res = await r.fetch();
    r.fulfill({ response: res, json: { ...(await res.json()), desktopApp: true } });
  });
}

test("file and folder pages link to the same view in the app", async ({ page }) => {
  await login(page);
  const pid = await wikiId(page);
  await page.goto(`/${pid}/guide.md`);
  await expect(page.locator("#open-in-app-btn")).toHaveAttribute("href", `beardrive://${pid}/guide.md`);
  await page.goto(`/${pid}/notes`);
  await expect(page.locator("#open-in-app-btn")).toHaveAttribute("href", `beardrive://${pid}/notes`);
});

test("Always open in the app is off by default and remembered", async ({ page }) => {
  await login(page);
  await page.goto("/");
  await openProjectMenu(page);
  const item = page.locator("#menu-open-in-app");
  await expect(item).toHaveAttribute("data-state", "unchecked");
  await item.click();
  await expect(item).toHaveAttribute("data-state", "checked");
  await page.reload();
  await openProjectMenu(page);
  await expect(page.locator("#menu-open-in-app")).toHaveAttribute("data-state", "checked");
  await page.locator("#menu-open-in-app").click(); // leave it off for other specs
  await expect(page.locator("#menu-open-in-app")).toHaveAttribute("data-state", "unchecked");
});

test("with the setting on, a tab tries the app once and stays put", async ({ page }) => {
  await recordHandoffs(page);
  await appSeen(page);
  await login(page);
  const pid = await wikiId(page);
  // Off (the default): nothing is tried.
  await page.goto(`/${pid}/guide.md`);
  await expect(page.locator("#open-in-app-btn")).toBeVisible();
  expect(await handoffs(page)).toEqual([]);

  await page.evaluate(() => localStorage.setItem("bdrive.openInApp.e2e@example.com", "1"));
  await page.goto(`/${pid}/guide.md`);
  await expect.poll(() => handoffs(page)).toEqual([`beardrive://${pid}/guide.md`]);
  // Nothing opened: the page is still the hub's file page, no error.
  await expect(page).toHaveURL(new RegExp(`/${pid}/guide\\.md$`));
  await expect(page.locator("#open-in-app-btn")).toBeVisible();
  // Same tab, another page, a reload: no second try, no loop.
  await page.goto(`/${pid}/notes`);
  await expect(page.locator("#open-in-app-btn")).toHaveAttribute("href", `beardrive://${pid}/notes`);
  expect(await handoffs(page)).toEqual([]);
  await page.reload();
  await expect(page.locator("#open-in-app-btn")).toBeVisible();
  expect(await handoffs(page)).toEqual([]);
  await page.evaluate(() => localStorage.removeItem("bdrive.openInApp.e2e@example.com"));
});

test("with the setting on but no app seen, nothing is tried", async ({ page }) => {
  await recordHandoffs(page);
  await login(page);
  const pid = await wikiId(page);
  await page.evaluate(() => localStorage.setItem("bdrive.openInApp.e2e@example.com", "1"));
  await page.goto(`/${pid}/guide.md`);
  await expect(page.locator("#open-in-app-btn")).toBeVisible();
  expect(await handoffs(page)).toEqual([]);
  await page.evaluate(() => localStorage.removeItem("bdrive.openInApp.e2e@example.com"));
});
