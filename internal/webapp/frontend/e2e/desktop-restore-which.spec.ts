import { test, expect } from "@playwright/test";

// UX round 4: a history row's "restore" puts back THAT row's version, while
// the drawer's "Restore previous" puts back the one BEFORE it — and both
// asked the same "Restore this version of index.md?". The confirm has to say
// which version it is about to put back, and whose.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test("row restore and Restore previous each name the version they put back", async ({ page }) => {
  await page.goto(`/${HUB_ID}/activity`);
  const row = page.locator(".hrestore-btn").first();
  await expect(row).toBeVisible();
  await row.click();
  const dlg = page.getByRole("dialog");
  await expect(dlg).toContainText(/version saved by .+ on /i);
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(dlg).toHaveCount(0);

  // The newest index.md row: its drawer offers the version before it.
  await page.locator(".hentry", { hasText: "index.md" }).first().locator(".hsel-btn").click();
  const prev = page.locator(".ap-restore");
  await expect(prev).toBeVisible();
  await prev.click();
  await expect(page.getByRole("dialog")).toContainText(/version from before .+ change on /i);
});
