import { test, expect } from "@playwright/test";

// beardrive:// links in the Mac app: the shell hands each one to the
// sidecar's /desktop/link (desktop_link.go), which validates it and shows the
// same view the hub URL would — against the TestE2EDesktop harness (:8994).

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const link = (u: string) => `/desktop/link?u=${encodeURIComponent(u)}`;

test("a link to a connected project opens that file's view", async ({ page }) => {
  await page.goto(link(`beardrive://${HUB_ID}/notes/plan.md`));
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/notes/plan\\.md$`));
  await expect(page.locator("main h1")).toContainText("Plan");
});

test("a link to a folder opens the folder", async ({ page }) => {
  await page.goto(link(`beardrive://${HUB_ID}/notes`));
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/notes$`));
  await expect(page.getByText("plan.md").first()).toBeVisible();
});

test("a project not on this Mac says so and offers the browser", async ({ page }) => {
  await page.goto(link("beardrive://p-0badc0de/notes/plan.md"));
  await expect(page.getByText("not connected on this Mac")).toBeVisible();
  await expect(page.locator("#open-in-browser")).toHaveAttribute("href", /\/p-0badc0de\/notes\/plan\.md$/);
});

test("a link that leaves the project is refused", async ({ page }) => {
  const res = await page.goto(link(`beardrive://${HUB_ID}/../../etc/passwd`));
  expect(res?.status()).toBe(400);
});
