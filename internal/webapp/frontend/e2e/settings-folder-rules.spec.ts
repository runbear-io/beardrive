import { test, expect } from "@playwright/test";
import { login, wikiId } from "./helpers";

/* Settings → People said "No exceptions — everyone gets the access above"
   while a folder rule made policies read-only (UX round 2, admin persona).
   The page now names the folders that have their own access. */
test("project settings name folders that have their own access", async ({ page }) => {
  await login(page);
  const pid = await wikiId(page);
  const put = await page.request.put(`/api/p/${pid}/folders`, { data: { prefix: "notes", default: "read" } });
  expect(put.ok()).toBeTruthy();
  try {
    await page.goto(`/${pid}/settings`);
    const rules = page.locator(".ps-folder-rules");
    await expect(rules).toContainText("notes/");
    await expect(rules).toContainText("Read for everyone");
    await expect(page.getByText("No exceptions — everyone gets the access above.")).toHaveCount(0);
  } finally {
    await page.request.delete(`/api/p/${pid}/folders?prefix=notes%2F`);
  }
  await page.goto(`/${pid}/settings`);
  await expect(page.locator(".ps-folder-rules")).toHaveCount(0);
});
