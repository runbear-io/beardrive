import { test, expect } from "@playwright/test";

// The Mac app's honest file page (v2 e1), against the TestE2EDesktop harness
// (:8994). media/report.txt is journaled locally but its bytes are only on the
// (fake) hub — what a lazy join leaves — so it is "on hub" until Open.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const ON_HUB = "media/report.txt";

test.use({ viewport: { width: 1280, height: 850 } });

test("no Edit on a read-only mount, and /edit/ falls back to the viewer", async ({ page }) => {
  await page.route(`**/api/p/${HUB_ID}/permissions`, (r) =>
    r.fulfill({ json: { default: "read", me: "read", creator: "e2e@example.com", grants: [] } }),
  );
  await page.goto(`/${HUB_ID}/index.md`);
  await expect(page.locator("main h1")).toContainText("Wiki-local");
  await expect(page.locator("#edit-btn")).toHaveCount(0);
  await page.goto(`/${HUB_ID}/edit/index.md`);
  await expect(page.locator("main h1")).toContainText("Wiki-local");
  await expect(page.locator(".cm-editor")).toHaveCount(0);
  await expect(page.locator("#edit-btn")).toHaveCount(0);
});

test("no Edit on desktop even with hub write access: there is no room to save to", async ({ page }) => {
  // The harness hub answers /permissions with me:"admin".
  await page.goto(`/${HUB_ID}/index.md`);
  await expect(page.locator("main h1")).toContainText("Wiki-local");
  await expect(page.locator("#share-btn")).toBeVisible(); // the write level did arrive
  await expect(page.locator("#edit-btn")).toHaveCount(0);
});

test("an absent file is badged on hub, and Open puts it on disk", async ({ page, request }) => {
  await page.goto(`/${HUB_ID}/media`);
  const row = page.locator(".dl-row", { hasText: "report.txt" });
  await expect(row.locator(".dl-onhub")).toHaveText(/on hub/i);

  await row.click();
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/media/report\\.txt`));
  await expect(page.locator(".sync-pill.on-hub")).toBeVisible();
  // Viewing reads through the cache/hub and does not hydrate.
  await expect(page.getByText("kept on the hub until opened")).toBeVisible();
  let absent = await (await request.get(`/api/desktop/p/${HUB_ID}/absent?prefix=media`)).json();
  expect(absent.absent).toEqual([ON_HUB]);

  await page.locator("#open-btn").click();
  await expect(page.locator(".sync-pill.on-hub")).toHaveCount(0);
  await expect(page.locator(".sync-pill")).toHaveText("Synced");
  absent = await (await request.get(`/api/desktop/p/${HUB_ID}/absent?prefix=media`)).json();
  expect(absent.absent).toEqual([]);
  await expect(page.locator("#reveal-btn")).toBeVisible();
});

test("Open refuses a path outside the project", async ({ request }) => {
  const r = await request.post(`/api/desktop/p/${HUB_ID}/open`, {
    headers: { "X-Bdrive-Desktop": "1" },
    data: { path: "../../etc/passwd" },
  });
  expect(r.status()).toBe(400);
});
