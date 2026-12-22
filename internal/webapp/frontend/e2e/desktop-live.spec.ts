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
  // The hub itself still answers (only the room is refused): the save is on
  // this Mac, which is not the same as offline.
  await expect(state).toContainText("On this Mac · saved");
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
  await expect(state).toContainText("On this Mac");
});

const REJOIN = "notes/rejoin.md";
const BLIP = "notes/blip.md";

async function openWeb(browser: import("@playwright/test").Browser, pid: string, file: string) {
  const web = await browser.newContext({ baseURL: HUB });
  const wp = await web.newPage();
  await wp.goto(`/${pid}/edit/${file}`);
  await wp.waitForURL(/auth\/login/);
  await wp.fill('input[name="email"]', "bob@x.io");
  await wp.fill('input[name="password"]', "e2e-comments-pass");
  await wp.click("button[type=submit]");
  await wp.waitForURL(new RegExp(`/${pid}/edit/`));
  await expect(wp.locator("#editor-state")).toHaveAttribute("data-collab", "live");
  return { web, wp };
}

// The Mac's /ycollab sockets, which a test can cut (the hub "goes away") and
// restore. While `down`, every reconnect is refused.
async function cuttableRoom(page: Page) {
  const sockets: WebSocketRoute[] = [];
  const ctl = { down: false, sockets };
  await page.routeWebSocket(/\/ycollab/, (ws) => {
    if (ctl.down) return ws.close();
    sockets.push(ws);
    ws.connectToServer();
  });
  return {
    async cut() {
      ctl.down = true;
      for (const ws of sockets.splice(0)) await ws.close();
    },
    restore() {
      ctl.down = false;
    },
  };
}

// The document as typed: each line without the peers' caret labels in it.
const editorText = (p: Page) =>
  p.evaluate(() =>
    Array.from(document.querySelectorAll(".cm-host .cm-line"))
      .map((l) => {
        const c = l.cloneNode(true) as HTMLElement;
        c.querySelectorAll(".cm-ySelectionCaret").forEach((e) => e.remove());
        return c.textContent;
      })
      .join("\n"),
  );
const count = (s: string, needle: string) => s.split(needle).length - 1;

test("hub comes back: the Mac rejoins live, every edit lands once", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${REJOIN}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, REJOIN);

  await typeAtEnd(page, "\nMac before.");
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac before.");

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /Mac before\.\nMac offline\.$/);
  await typeAtEnd(page, "\nMac offline.");
  await saved; // the offline edit is on the Mac's disk
  await typeAtEnd(wp, "\nWeb meanwhile.");

  // The hub is back: no reopen, the pill goes live by itself.
  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(state).toContainText("Live");
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac offline.");
  await expect(page.locator(".cm-host .cm-content")).toContainText("Web meanwhile.");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  const text = await editorText(page);
  for (const line of ["The hub comes back.", "Mac before.", "Mac offline.", "Web meanwhile."]) {
    expect(count(text, line), line).toBe(1);
  }

  // Live again for real: typing on either side reaches the other.
  await typeAtEnd(page, "\nMac after.");
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac after.");
  // And the hub's file ends up holding every line, once.
  await expect
    .poll(async () => {
      const r = await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(REJOIN)}`);
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toMatch(/Mac before\.[\s\S]*Mac after\./);
  const file = await (await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(REJOIN)}`)).text();
  for (const line of ["Mac before.", "Mac offline.", "Web meanwhile.", "Mac after."]) {
    expect(count(file, line), line).toBe(1);
  }
  await page.screenshot({ path: "test-results/desktop-live-rejoin.png" });
  await web.close();
});

test("a socket blip shorter than the grace never shows Offline", async ({ page }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${BLIP}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  // Every value the pill takes from here on.
  await page.evaluate(() => {
    const el = document.getElementById("editor-state")!;
    const w = window as unknown as { seen: string[] };
    w.seen = [];
    new MutationObserver(() => w.seen.push(el.getAttribute("data-collab") + "|" + el.textContent)).observe(el, {
      attributes: true,
      childList: true,
      subtree: true,
      characterData: true,
    });
  });
  await room.cut();
  await typeAtEnd(page, "\nTyped in the blip.");
  await page.waitForTimeout(1_500);
  room.restore();
  await page.waitForTimeout(5_000); // past the grace
  await expect(state).toHaveAttribute("data-collab", "live");
  const seen = await page.evaluate(() => (window as unknown as { seen: string[] }).seen);
  expect(seen.filter((s) => /offline|solo|Offline/.test(s))).toEqual([]);
  // The typing rode the socket back: the hub's file holds it, once.
  await expect
    .poll(async () => {
      const r = await page.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(BLIP)}`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      });
      return r.ok() ? count(await r.text(), "Typed in the blip.") : -1;
    }, { timeout: 15_000 })
    .toBe(1);
});

const RACED = "notes/raced.md";
const ALONE = "notes/alone.md";

test("daemon pushes the offline save before the rejoin: the text lands once", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${RACED}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, RACED);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /Mac offline\.$/);
  await typeAtEnd(page, "\nMac offline.");
  const disk = (await saved).request().postData() ?? "";
  // The daemon carries the Mac's local save to the hub (no daemon runs here:
  // the same text, PUT the way any outside write arrives). The hub splices it
  // into the room as new items, before the Mac gets back in.
  const put = await page.request.put(`${HUB}/api/p/${pid}/upload/content?path=${encodeURIComponent(RACED)}`, {
    headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "text/plain; charset=utf-8" },
    data: disk,
  });
  expect(put.ok(), await put.text()).toBe(true);
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac offline.");
  // Typing within about a second of an outside write lands it in the hub's
  // file twice even with no Mac in the room — a separate hub race, reproduced
  // web-only. Let the room settle first, so this test measures the rejoin.
  await page.waitForTimeout(3_000);

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await typeAtEnd(wp, "\nWeb after.");
  await expect(page.locator(".cm-host .cm-content")).toContainText("Web after.");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) expect(count(await editorText(p), "Mac offline.")).toBe(1);
  await expect
    .poll(async () => {
      const r = await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(RACED)}`);
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toContain("Web after.");
  const file = await (await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(RACED)}`)).text();
  expect(count(file, "Mac offline.")).toBe(1);
  await web.close();
});

test("alone in the room: the Mac rejoins with its own document", async ({ page }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${ALONE}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /Alone offline\.$/);
  await typeAtEnd(page, "\nAlone offline.");
  await saved;
  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await typeAtEnd(page, "\nAlone after.");
  await expect
    .poll(async () => {
      const r = await page.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(ALONE)}`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      });
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toMatch(/Nobody else is here\.\n+Alone offline\.\nAlone after\.\n?$/);
});

const KEPT = "notes/kept.md";
const EXITGRACE = "notes/exitgrace.md";

test("typing goes on after the pushed save: the rejoin lands it once", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${KEPT}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, KEPT);
  const copies = localPuts(page);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /Mac offline\.$/);
  await typeAtEnd(page, "\nMac offline.");
  const disk = (await saved).request().postData() ?? "";
  // The daemon pushes that save; the hub splices it into the room.
  const put = await page.request.put(`${HUB}/api/p/${pid}/upload/content?path=${encodeURIComponent(KEPT)}`, {
    headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "text/plain; charset=utf-8" },
    data: disk,
  });
  expect(put.ok(), await put.text()).toBe(true);
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac offline.");
  await page.waitForTimeout(3_000); // past the separate hub race (see the test above)
  // The Mac keeps typing: the buffer now has more than the pushed save.
  await typeAtEnd(page, "\nMac more.");

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac more.");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) {
    const t = await editorText(p);
    expect(count(t, "Mac offline."), t).toBe(1);
    expect(count(t, "Mac more."), t).toBe(1);
  }
  await expect
    .poll(async () => {
      const r = await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(KEPT)}`);
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toContain("Mac more.");
  const file = await (await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(KEPT)}`)).text();
  expect(count(file, "Mac offline."), file).toBe(1);
  // No conflict copy: nothing was parked, here or on the hub.
  expect(copies.filter((u) => /conflict/i.test(decodeURIComponent(u)))).toEqual([]);
  const tree = await (await wp.request.get(`${HUB}/api/p/${pid}/files`)).text().catch(() => "");
  expect(tree).not.toMatch(/kept[^"]*conflict/i);
  await web.close();
});

test("page closed inside the leave grace: the typing reaches the local file", async ({ page }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${EXITGRACE}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  await room.cut();
  // The hub is really gone: its room answers nothing over HTTP either.
  await page.route(/\/ycollab\/sync/, (r) => r.abort());
  await typeAtEnd(page, "\nClosed in the grace.");
  await expect(state).toHaveAttribute("data-collab", "live"); // still inside the grace
  const saved = page.context().waitForEvent("response", {
    predicate: (r) =>
      r.request().method() === "PUT" &&
      r.url().includes("/file?path=") &&
      r.status() === 200 &&
      /Closed in the grace\.$/.test(r.request().postData() ?? ""),
    timeout: 10_000,
  });
  // Close the editor: open another file. (A real tab close sends the same
  // request with keepalive; Playwright's request interception aborts those
  // on unload, so the page stays up here.)
  await page.getByRole("button", { name: /^blip\.md/ }).first().click();
  await saved;
});

const REWORDED = "notes/reworded.md";
const EXITMATCH = "notes/exitmatch.md";

// Option A (a duplicate over a loss): a teammate's version of the Mac's line
// is the same bytes whether the Mac's line was pushed (reworded) or not (a
// near-copy), so both keep both versions, as v2 did.
test("a teammate rewords the pushed line while the Mac is offline: both versions stay", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${REWORDED}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, REWORDED);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /Mac offline\.$/);
  await typeAtEnd(page, "\nMac offline.");
  const disk = (await saved).request().postData() ?? "";
  const put = await page.request.put(`${HUB}/api/p/${pid}/upload/content?path=${encodeURIComponent(REWORDED)}`, {
    headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "text/plain; charset=utf-8" },
    data: disk,
  });
  expect(put.ok(), await put.text()).toBe(true);
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac offline.");
  await page.waitForTimeout(3_000); // past the separate hub race
  // The teammate rewords the Mac's pushed line: "." becomes "!".
  await typeAtEnd(wp, "");
  await wp.keyboard.press("Backspace");
  await wp.keyboard.type("!");
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac offline!");
  await typeAtEnd(page, "\nMac more.");

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Mac more.");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) {
    const t = await editorText(p);
    expect(count(t, "Mac offline."), t).toBe(1);
    expect(count(t, "Mac offline!"), t).toBe(1);
    expect(count(t, "Mac more."), t).toBe(1);
  }
  await expect
    .poll(async () => {
      const r = await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(REWORDED)}`);
      return r.ok() ? await r.text() : "";
    }, { timeout: 15_000 })
    .toContain("Mac more.");
  const file = await (await wp.request.get(`${HUB}/api/p/${pid}/file?path=${encodeURIComponent(REWORDED)}`)).text();
  expect(count(file, "Mac offline."), file).toBe(1);
  expect(count(file, "Mac offline!"), file).toBe(1);
  await web.close();
});

test("closed inside the grace after the disk moved: the write is parked, not overwritten", async ({ page }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${EXITMATCH}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  await room.cut();
  await page.route(/\/ycollab\/sync/, (r) => r.abort());
  await typeAtEnd(page, "\nClosed in the grace.");
  // The daemon pulls a teammate's write onto the disk in those seconds.
  const moved = await page.evaluate(
    async ([pid, path]) => {
      const r = await fetch(`/api/p/${pid}/file?path=${encodeURIComponent(path)}`, {
        method: "PUT",
        headers: { "X-Bdrive-Desktop": "1", "Content-Type": "text/plain; charset=utf-8" },
        body: "# Exit match\n\nA teammate's version, pulled in.\n",
      });
      return r.status;
    },
    [pid, EXITMATCH],
  );
  expect(moved).toBe(200);
  await expect(state).toHaveAttribute("data-collab", "live"); // still inside the grace
  const exit = page.context().waitForEvent("response", {
    predicate: (r) =>
      r.request().method() === "PUT" &&
      r.url().includes("/file?path=") &&
      /Closed in the grace\.$/.test(r.request().postData() ?? ""),
    timeout: 10_000,
  });
  await page.getByRole("button", { name: /^blip\.md/ }).first().click();
  const res = await exit;
  expect(res.request().headers()["if-match"], "the exit is conditional").toBeTruthy();
  expect(res.status()).toBe(200);
  // Parked beside the file, so the teammate's version stays the file.
  expect(((await res.json()) as { parked?: string }).parked ?? "").toMatch(/conflict/i);
});

const DELETED = "notes/deleted.md";

test("the Mac deletes part of its offline typing, a teammate edits: the rest survives", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${DELETED}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, DELETED);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const first = landed(page, /Alpha line\.\nBravo is a much longer line here\.$/);
  await typeAtEnd(page, "\nAlpha line.\nBravo is a much longer line here.");
  await first;
  // A second save that only deletes: the Bravo line goes.
  const second = landed(page, /Alpha line\.$/);
  await page.keyboard.press("Shift+Home");
  await page.keyboard.press("Backspace");
  await page.keyboard.press("Backspace");
  await second;
  await typeAtEnd(wp, "\nWeb line.");

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Alpha line.");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) {
    const t = await editorText(p);
    expect(count(t, "Alpha line."), t).toBe(1);
    expect(count(t, "Web line."), t).toBe(1);
    expect(t).not.toContain("Bravo");
  }
  await web.close();
});

const NEARCOPY = "notes/nearcopy.md";

test("offline, the Mac and a teammate write near-copies of one line: both stay", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${NEARCOPY}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, NEARCOPY);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /ship Friday$/);
  await typeAtEnd(page, "\n- Decision: ship Friday");
  await saved; // never pushed: no daemon here
  await typeAtEnd(wp, "\n- Decision: ship Monday");

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(wp.locator(".cm-host .cm-content")).toContainText("ship Friday");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) {
    const t = await editorText(p);
    expect(count(t, "ship Friday"), t).toBe(1);
    expect(count(t, "ship Monday"), t).toBe(1);
  }
  await web.close();
});

const INTRALINE = "notes/intraline.md";

test("offline, the Mac and a teammate both add to one existing line: both stay", async ({ page, browser }) => {
  const pid = await projectId(page);
  const room = await cuttableRoom(page);
  await page.goto(`/${pid}/edit/${INTRALINE}`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "live");
  const { web, wp } = await openWeb(browser, pid, INTRALINE);

  await room.cut();
  await expect(state).toHaveAttribute("data-collab", "solo", { timeout: 15_000 });
  const saved = landed(page, /review Friday$/);
  await typeAtEnd(page, ", ready for review Friday");
  await saved;
  await typeAtEnd(wp, ", ready for review Monday");

  room.restore();
  await expect(state).toHaveAttribute("data-collab", "live", { timeout: 20_000 });
  await expect(wp.locator(".cm-host .cm-content")).toContainText("Friday");
  await expect.poll(async () => (await editorText(page)) === (await editorText(wp))).toBe(true);
  for (const p of [page, wp]) {
    const t = await editorText(p);
    expect(t).toContain("Friday");
    expect(t).toContain("Monday");
  }
  await web.close();
});
