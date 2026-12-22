import { test, expect } from "@playwright/test";

// UX round 4: while the hub hangs, the Mac app's proxy gives up after 10s
// with `502 hub unreachable: <Go error>`. The request may already be on the
// hub's socket, so a "failed" write can still land at the thaw: a public link
// appeared after the user had been told sharing failed, and a folder's access
// changed after "Can't reach the hub". A write that timed out must say its
// outcome is unknown, never leak the Go error, and re-check what is true.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const HUNG = 'hub unreachable: Post "http://127.0.0.1:1/api/p/x/shares": context deadline exceeded (Client.Timeout exceeded while awaiting headers)';

test("a public link that timed out says it may still be created, with no raw error", async ({ page }) => {
  await page.route(`**/api/p/${HUB_ID}/shares`, (r) =>
    r.request().method() === "POST" ? r.fulfill({ status: 502, body: HUNG }) : r.fallback(),
  );
  await page.goto(`/${HUB_ID}/index.md`);
  await page.locator("#share-btn").click();
  await page.locator("#share-public").selectOption("public");
  const t = page.locator("[data-sonner-toast], .toast").filter({ hasText: /hub/i }).first();
  await expect(t).toBeVisible();
  await expect(t).not.toContainText("context deadline");
  await expect(t).not.toContainText("Post ");
  await expect(t).toContainText(/may still/i);
});

test("a folder access change that timed out says it may still apply", async ({ page }) => {
  await page.route(`**/api/p/${HUB_ID}/folders`, (r) =>
    r.request().method() === "PUT" ? r.fulfill({ status: 502, body: HUNG.replace("Post", "Put") }) : r.fallback(),
  );
  await page.goto(`/${HUB_ID}/notes`);
  await page.locator("#share-btn").click();
  await page.getByLabel("Access for everyone in the workspace").selectOption("write");
  const t = page.locator("[data-sonner-toast], .toast").filter({ hasText: /hub/i }).first();
  await expect(t).toBeVisible();
  await expect(t).toContainText(/may still/i);
});
