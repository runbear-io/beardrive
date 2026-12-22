import { test, expect } from "@playwright/test";

// The sidebar tree must close a folder it opened (v2 list item 10): a second
// click on the open folder, or its chevron, hides its children. Against the
// TestE2EDesktop harness (:8994), whose drafts/ holds todo.md and page.html.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test.use({ viewport: { width: 1280, height: 850 } });

type Page = import("@playwright/test").Page;
const row = (page: Page, p: string) => page.locator(`#tree .row[data-path="${p}"]`);

// The bug folded the folder for a frame and re-opened it on the next render
// (any refetch re-ran the reveal-the-route effect), so look again after the
// tree has had time to settle rather than at the first collapsed frame.
async function expectCollapsed(page: Page, folder: string, child: string) {
  await expect(row(page, folder)).toHaveAttribute("aria-expanded", "false");
  await page.waitForTimeout(1500);
  await expect(row(page, folder)).toHaveAttribute("aria-expanded", "false");
  await expect(row(page, child)).toHaveCount(0);
}

test("clicking an open folder again collapses it", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  await row(page, "drafts").click();
  await expect(row(page, "drafts/todo.md")).toBeVisible();
  await row(page, "drafts").click();
  await expectCollapsed(page, "drafts", "drafts/todo.md");
});

test("the chevron collapses the folder holding the open file", async ({ page }) => {
  await page.goto(`/${HUB_ID}/drafts/todo.md`);
  await expect(row(page, "drafts/todo.md")).toBeVisible();
  await row(page, "drafts").locator(".chev").click();
  await expectCollapsed(page, "drafts", "drafts/todo.md");
});

test("clicking the open folder that holds the open file collapses it", async ({ page }) => {
  await page.goto(`/${HUB_ID}/drafts/todo.md`);
  await expect(row(page, "drafts/todo.md")).toBeVisible();
  await row(page, "drafts").click();
  await expectCollapsed(page, "drafts", "drafts/todo.md");
});
