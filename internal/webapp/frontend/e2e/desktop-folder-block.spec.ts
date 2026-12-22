import { test, expect } from "@playwright/test";

// UX round 4: choosing "No access" for someone on a folder went through an
// "Add" button and a toast reading "reader@example.com added." — it reads
// like a grant. The button and the toast must say what actually happened.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test("blocking someone from a folder says so, not 'added'", async ({ page }) => {
  await page.route(`**/api/p/${HUB_ID}/folders`, (r) =>
    r.request().method() === "PUT" ? r.fulfill({ status: 200, contentType: "application/json", body: "{}" }) : r.fallback(),
  );
  await page.goto(`/${HUB_ID}/notes`);
  await page.locator("#share-btn").click();
  await page.getByLabel("Add someone to this folder").fill("blocked@example.com");
  await page.getByLabel("Access for the person being added").selectOption("none");
  const btn = page.getByRole("button", { name: "Block", exact: true });
  await expect(btn).toBeVisible();
  await btn.click();
  const t = page.locator("[data-sonner-toast]").filter({ hasText: "blocked@example.com" });
  await expect(t).toContainText("can't open this folder");
  await expect(t).not.toContainText("added");
});
