import { test, expect, type Page, type WebSocketRoute } from "@playwright/test";

// The Mac editor in the hub's live room (v2 e4). The sidecar
// (TestE2EDesktopComments, :8998) proxies /ycollab to a REAL hub (:8999), so
// with the hub reachable the Mac and a browser on the hub edit one document.
// With the room unreachable the Mac falls back to the solo local save
// (PUT /file with If-Match), and says so.

const APP = "http://localhost:8998";
const HUB = "http://localhost:8999";
const TOKEN = "tok-e2e-comments";
const FILE = "notes/live.md";
// One file per test: no daemon runs in the harness, so the hub and the Mac's
// disk never converge after a test changes one of them.
const SOLO = "notes/solo.md";
const DROP = "notes/drop.md";

test.use({ baseURL: APP, viewport: { width: 1280, height: 850 } });
test.describe.configure({ mode: "serial" });

async function projectId(page: Page) {
  const out = await (await page.request.get("/api/projects")).json();
  return out.projects[0].id as string;
}

// Every local save the Mac page sends: in live mode there must be none.
function localPuts(page: Page) {
  const puts: string[] = [];
  page.on("request", (r) => {
    if (r.method() === "PUT" && r.url().includes("/file?path=")) puts.push(r.url());
  });
  return puts;
}

async function typeAtEnd(page: Page, text: string) {
  await page.locator(".cm-host .cm-content").click();
  await page.keyboard.press("ControlOrMeta+End");
  await page.keyboard.type(text);
}

test("Mac and web type into one live document", async ({ page, browser }) => {
  const pid = await projectId(page);
  const puts = localPuts(page);
  await page.goto(`/${pid}/edit/${FILE}`);
  const macState = page.locator("#editor-state");
  await expect(macState).toHaveAttribute("data-collab", "live");

  // The browser on the hub itself, signed in as the same account.
  const web = await browser.newContext({ baseURL: HUB });
  const wp = await web.newPage();
  await wp.goto(`/${pid}/edit/${FILE}`);
  await wp.waitForURL(/auth\/login/);
  await wp.fill('input[name="email"]', "bob@x.io");
  await wp.fill('input[name="password"]', "e2e-comments-pass"); // the harness's test account
  await wp.click("button[type=submit]");
  await wp.waitForURL(new RegExp(`/${pid}/edit/`));
  await expect(wp.locator("#editor-state")).toHaveAttribute("data-collab", "live");

  await typeAtEnd(page, "\nMac line.");
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac line.");
  await typeAtEnd(wp, "\nWeb line.");
  await expect(page.locator(".cm-host .cm-content")).toContainText("Web line.");
  await expect(page.locator(".cm-host .cm-content")).toContainText("Mac line.");

  // The hub's room writes the file; the Mac never wrote its own copy.
  await expect
    .poll(async () => {
      const r = await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(FILE)}`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      });
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toMatch(/Mac line\.[\s\S]*Web line\./);
  await expect(macState).toContainText("Live");
  expect(puts).toEqual([]);
  // The Mac's own disk trails the hub (no daemon here at all): its reads of
  // the file are not a stranger's write, and never replace the room.
  await expect(page.locator("#peer-wrote")).toHaveCount(0);
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac line.");
  await page.screenshot({ path: "test-results/desktop-live-mac.png" });
  await web.close();
});

// The working folder is written by the sidecar's PUT /file; with no daemon in
// the harness the local read route still serves the volume store, so what
// landed is read off the PUTs the sidecar answered 200.
function landed(page: Page, re: RegExp) {
  return page.waitForResponse(
    (r) =>
      r.request().method() === "PUT" &&
      r.url().includes("/file?path=") &&
      r.status() === 200 &&
      re.test(r.request().postData() ?? ""),
    { timeout: 15_000 },
  );
}

test("room unreachable: the Mac saves solo to the working folder", async ({ page }) => {
  const pid = await projectId(page);
  // Every socket the room is asked for is refused, as when the hub is down.
  await page.routeWebSocket(/\/ycollab/, (ws) => ws.close());
  await page.goto(`/${pid}/edit/${SOLO}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "solo");
  const saved = landed(page, /The hub is down\.\s*\nOffline line\.$/);
  await typeAtEnd(page, "\nOffline line.");
  await saved;
  await expect(state).toContainText("Offline · saved");
});

test("hub drops mid-edit: nothing typed is lost, the Mac saves it locally", async ({ page }) => {
  const pid = await projectId(page);
  const sockets: WebSocketRoute[] = [];
  let down = false;
  await page.routeWebSocket(/\/ycollab/, (ws) => {
    if (down) return ws.close();
    sockets.push(ws);
    ws.connectToServer();
  });
  const puts = localPuts(page);
  await page.goto(`/${pid}/edit/${DROP}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  await typeAtEnd(page, "\nBefore the drop.");
  // The hub writes it before it goes away. The Mac's disk never sees that
  // write (no daemon here): the worst split a drop can leave behind.
  await expect
    .poll(async () => {
      const r = await page.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(DROP)}`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      });
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toContain("Before the drop.");
  await expect(state).toHaveAttribute("data-state", "clean");
  expect(puts).toEqual([]); // live: the room writes, not the Mac
  // The hub goes away: the socket closes and every retry is refused.
  down = true;
  const saved = landed(page, /mid-edit\.\s*\nBefore the drop\.\nAfter the drop\.$/);
  for (const ws of sockets) await ws.close();
  await expect(state).toHaveAttribute("data-collab", "solo");
  await typeAtEnd(page, "\nAfter the drop.");
  await saved;
  await expect(state).toContainText("Offline");
});
