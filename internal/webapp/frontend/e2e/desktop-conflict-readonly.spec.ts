import { test, expect } from "@playwright/test";

// UX round 6: a conflict copy in a folder this account can only read showed a
// banner with no Keep or Remove and no word on why, so "Resolve" on Home led
// to a page with nothing to resolve. The banner now says why and who can.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const ORIG = "notes/plan.md";
const COPY = "notes/plan.bdrive-conflict-Laptop-20261222T120000Z.md";
const SHA = "a".repeat(64);

test("a conflict copy in a read-only folder says why it can't be resolved here", async ({ page }) => {
  // notes/ is read-only for this account (the harness hub answers "admin").
  await page.route("**/api/p/*/folders", (route) =>
    route.fulfill({ json: { folders: [{ prefix: "notes/", default: "read", grants: [], me: "read" }], scope: "e2e-scope" } }),
  );
  await page.route("**/api/p/*/resolve?*", async (route) => {
    const url = new URL(route.request().url());
    if (url.searchParams.get("path") !== COPY) return route.continue();
    url.searchParams.set("path", ORIG);
    const res = await route.fetch({ url: url.toString() });
    const json = await res.json();
    json.entry = { ...json.entry, path: COPY, name: COPY.split("/").pop() };
    json.original_exists = true;
    await route.fulfill({ response: res, json });
  });
  await page.route(`**/file?path=${encodeURIComponent(COPY)}*`, (route) =>
    route.fulfill({ status: 200, body: "the laptop's version\n", headers: { ETag: `"${SHA}"`, "Content-Type": "text/markdown" } }),
  );

  await page.goto(`/${HUB_ID}/${COPY}`);
  const banner = page.locator(".vbanner");
  await expect(banner).toContainText("Conflict copy");
  await expect(banner.getByRole("button", { name: "Keep this version" })).toHaveCount(0);
  await expect(banner).toContainText("You can only read notes/, so you can’t resolve this conflict here. Ask someone who can edit it.");
});
