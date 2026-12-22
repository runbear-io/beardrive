import { test, expect } from "@playwright/test";
import type { Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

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

// A link that arrives while the window is open must not cost the user what
// they were typing (PR #501 review, should-fix 2). The shell delivers it the
// way main.rs open_link does: to the loaded page's in-app opener when there
// is one, else as a full load of /desktop/link (all a window still loading
// can take).
// The second argument is the shell's fresh-code URL (here the link route
// itself, which the harness cookie already opens).
async function deliver(page: Page, u: string) {
  await page.evaluate((u) => {
    const w = window as unknown as { __bdriveOpenLink?: (u: string, fallback: string) => void };
    const fallback = "/desktop/link?u=" + encodeURIComponent(u);
    if (w.__bdriveOpenLink) w.__bdriveOpenLink(u, fallback);
    else location.replace(fallback);
  }, u);
}

test("a link arriving mid-edit keeps the typed text", async ({ page, baseURL }) => {
  const port = new URL(baseURL ?? "http://localhost:8994").port;
  const file = join(tmpdir(), "bdrive-e2e-desktop" + (port === "8994" ? "" : "-" + port), "wiki-local", "drafts", "link-note.md");
  await page.goto(`/${HUB_ID}/edit/drafts/link-note.md`);
  const content = page.locator(".cm-host .cm-content");
  await expect(content).toBeVisible();
  // This harness's hub has no co-editing room: the editor saves solo into the
  // working folder (desktop-open.spec.ts). With a room, the text rides it.
  await expect(page.locator("#editor-state")).toHaveAttribute("data-collab", "solo");
  await content.click();
  await page.keyboard.press("ControlOrMeta+End");
  await page.keyboard.type("Typed just before a link came in.");
  await page.evaluate(() => ((window as unknown as { __marker: number }).__marker = 1));
  await deliver(page, `beardrive://${HUB_ID}/notes/plan.md`);
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/notes/plan\\.md$`));
  await expect(page.locator("main h1")).toContainText("Plan");
  // No reload: Chromium happens to finish a keepalive save on unload, but
  // WKWebView (the app's web view) does not promise to, so the page itself
  // must survive and its editor hand the text over as it closes.
  expect(await page.evaluate(() => (window as unknown as { __marker?: number }).__marker)).toBe(1);
  await expect.poll(() => { try { return readFileSync(file, "utf8"); } catch { return ""; } }).toContain("Typed just before a link came in.");
});

test("a link to a project not on this Mac, mid-session, stays on the page", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  await expect(page.locator("main h1")).toContainText("Wiki-local");
  await page.evaluate(() => ((window as unknown as { __marker: number }).__marker = 1));
  await deliver(page, "beardrive://p-0badc0de/notes/plan.md");
  await expect(page.getByText("not connected on this Mac")).toBeVisible();
  // In-app: the same document, so nothing on it was thrown away.
  expect(await page.evaluate(() => (window as unknown as { __marker?: number }).__marker)).toBe(1);
});

// The page can't ask (sidecar gone, cookie expired): it takes the shell's
// fresh code rather than a wrong message or a silent nothing.
for (const [why, answer] of [
  ["the fetch fails", "abort"],
  ["the sidecar answers 401", 401],
] as const) {
  test(`a link the page can't look up (${why}) falls back to the fresh code`, async ({ page }) => {
    await page.goto(`/${HUB_ID}/index.md`);
    await expect(page.locator("main h1")).toContainText("Wiki-local");
    await page.route("**/desktop/link?**", (r) => {
      if (!(r.request().headers()["accept"] ?? "").includes("application/json")) return r.continue();
      return answer === "abort" ? r.abort() : r.fulfill({ status: answer, body: "signed out" });
    });
    await deliver(page, `beardrive://${HUB_ID}/notes/plan.md`);
    await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/notes/plan\\.md$`));
    await expect(page.getByText("not a link to a file or folder")).toHaveCount(0);
  });
}
