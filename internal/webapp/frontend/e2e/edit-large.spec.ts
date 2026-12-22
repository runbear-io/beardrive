import { test, expect } from "@playwright/test";
import { login, wikiId } from "./helpers";

/* A file over the editor's 1 MB limit cannot be edited in the app, so the
   page must not offer Edit. UX round 2: all three reviewers clicked Edit on a
   10 MB / 101 MiB file and got "too large to edit in the browser" beside a
   "saved just now" chip, though nothing had been saved. */

test("a file too large to edit has no Edit button and no save chip", async ({ page }) => {
  await login(page);
  const id = await wikiId(page);
  const file = `big-${Date.now()}.txt`;
  const body = "0123456789abcdef\n".repeat(70_000); // ~1.2 MB of text
  const put = await page.request.put(`/api/p/${id}/upload/content?path=${encodeURIComponent(file)}`, { data: body });
  expect(put.ok()).toBeTruthy();

  // A small file still offers Edit, so the check below is not vacuous.
  await page.goto(`/${id}/index.md`);
  await expect(page.locator("#edit-btn")).toBeVisible();

  await page.goto(`/${id}/${file}`);
  await expect(page.locator("#history-btn")).toBeVisible();
  await expect(page.locator("#edit-btn")).toHaveCount(0);

  // A deep link straight into the editor explains, and claims no save.
  await page.goto(`/${id}/edit/${file}`);
  await expect(page.getByText("too large to edit")).toBeVisible();
  await expect(page.locator("#editor-state")).toHaveCount(0);

  await page.request.post(`/api/p/${id}/remove`, { data: { path: file } }).catch(() => {});
});
