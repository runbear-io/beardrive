import { test, expect } from "@playwright/test";
import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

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

test("Edit is back on desktop for a writable file, and saves into the working folder", async ({ page, request }) => {
  // The harness hub answers /permissions with me:"admin". drafts/todo.md is
  // this spec's own file, so no other spec sees the edit.
  await page.goto(`/${HUB_ID}/drafts/todo.md`);
  await expect(page.locator("main h1")).toContainText("Todo");
  await page.locator("#edit-btn").click();
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/edit/drafts/todo\\.md$`));
  const content = page.locator(".cm-host .cm-content");
  await expect(content).toBeVisible();
  // This harness's hub has no co-editing room, so the editor leaves it and
  // saves solo into the working folder (desktop-live.spec.ts has a real one).
  await expect(page.locator("#editor-state")).toHaveAttribute("data-collab", "solo");
  const saved = page.waitForResponse(
    (r) => r.request().method() === "PUT" && r.url().includes(`/api/p/${HUB_ID}/file?path=drafts%2Ftodo.md`),
  );
  await content.click();
  await page.keyboard.press("ControlOrMeta+End");
  await page.keyboard.type("\nEdited on the Mac.\n");
  const res = await saved;
  expect(res.status()).toBe(200);
  // A second burst saves on top of the first: its If-Match is the sha the
  // first save answered, which is what the working file now holds.
  const again = page.waitForResponse(
    (r) => r.request().method() === "PUT" && r.url().includes(`/api/p/${HUB_ID}/file?path=drafts%2Ftodo.md`),
  );
  await page.keyboard.type("Second line.\n");
  const res2 = await again;
  expect(res2.status()).toBe(200);
  expect(res2.request().headers()["if-match"]).toBe((await res.json()).sha);
  // A base the file no longer holds is refused, in words.
  const stale = await request.put(`/api/p/${HUB_ID}/file?path=drafts/todo.md&base=${"0".repeat(64)}`, {
    headers: { "X-Bdrive-Desktop": "1" },
    data: "clobber",
  });
  expect(stale.status()).toBe(409);
  expect(await stale.text()).toContain("changed since you opened it");
  // (Journaling after one cycle is TestDesktopWriteSavesThroughTheWorkingFolder:
  // a cycle in this harness drops its fake peer journal, see e2e_desktop_test.)
});

// #441: the tree badges an on-hub file the way the folder listing does.
test("the tree badges an on-hub file too", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  const folder = page.locator('#tree .row[data-path="media"]');
  await folder.locator(".chev").click();
  await expect(page.locator(`#tree .row[data-path="${ON_HUB}"] .dl-onhub`)).toHaveText(/on hub/i);
  await expect(folder.locator(".dl-onhub")).toHaveCount(0); // folders are never badged
});

// #447: HTML edits on the Mac too — as its markup, in the text editor, with
// the same solo save as markdown. The visual editor (and its toggle) stays
// hub-only: it saves through a worker that speaks only the hub's routes.
// The harness's working folder (e2e_desktop_test.go: TMPDIR/bdrive-e2e-desktop,
// "-<port>" when BDRIVE_E2E_DESKTOP_ADDR moves it off :8994).
function onDisk(baseURL: string | undefined, rel: string): string {
  const port = new URL(baseURL ?? "http://localhost:8994").port;
  const home = join(tmpdir(), "bdrive-e2e-desktop" + (port === "8994" ? "" : "-" + port));
  try {
    return readFileSync(join(home, "wiki-local", rel), "utf8");
  } catch {
    return "";
  }
}

test("an HTML file edits as source on desktop and saves like markdown", async ({ page, baseURL }) => {
  await page.goto(`/${HUB_ID}/drafts/page.html`);
  await page.locator("#edit-btn").click();
  await expect(page).toHaveURL(new RegExp(`/${HUB_ID}/edit/drafts/page\\.html$`));
  const content = page.locator(".cm-host .cm-content");
  await expect(content).toContainText("<h1>Page</h1>");
  await expect(page.locator("#edit-source-btn")).toHaveCount(0);
  const saved = page.waitForResponse(
    (r) => r.request().method() === "PUT" && r.url().includes(`/api/p/${HUB_ID}/file?path=drafts%2Fpage.html`),
  );
  await content.click();
  await page.keyboard.press("ControlOrMeta+End");
  // Plain text: a typed tag would be auto-closed by the editor's HTML mode.
  await page.keyboard.type("Edited on the Mac.");
  expect((await saved).status()).toBe(200);
  // The bytes the working folder holds, not just the answer: exactly the
  // seed plus what was typed.
  await expect
    .poll(() => onDisk(baseURL, "drafts/page.html"))
    .toBe("<h1>Page</h1>\n<p>first</p>\nEdited on the Mac.");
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
  await expect(page.locator(".sync-pill")).toHaveText("On this Mac");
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
