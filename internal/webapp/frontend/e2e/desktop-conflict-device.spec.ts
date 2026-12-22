import { test, expect } from "@playwright/test";

// UX round 6: Home's conflict card read "A diverged copy from
// Cam-s-MacBook-Pro" — the slug from the copy's file name — while the banner,
// History and Devices all say "Cam's MacBook Pro". The card now takes the
// name from the history Home already loaded.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const COPY = "notes/plan.bdrive-conflict-Cam-s-MacBook-Pro-20261222T120000Z.md";

test("Home's conflict card names the device as history does", async ({ page }) => {
  await page.route("**/api/p/*/summary*", async (route) => {
    if (new URL(route.request().url()).searchParams.get("paths_only")) return route.continue();
    const res = await route.fetch();
    const json = await res.json();
    json.conflicts = [{ path: COPY, original: "notes/plan.md", device: "Cam-s-MacBook-Pro" }];
    await route.fulfill({ response: res, json });
  });
  await page.route("**/api/p/*/history?*", async (route) => {
    const res = await route.fetch();
    const json = await res.json();
    for (const en of json.entries || []) en.device = { ...en.device, name: "Cam’s MacBook Pro" };
    await route.fulfill({ response: res, json });
  });
  await page.goto("/" + HUB_ID);
  await expect(page.getByText("Sync conflict on")).toBeVisible();
  await expect(page.getByText("A diverged copy from Cam’s MacBook Pro was kept beside it")).toBeVisible();
});
