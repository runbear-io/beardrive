import { test, expect } from "@playwright/test";
import { login, wikiId } from "./helpers";

/* Bench-2b: Measure Edit entry requests, 1-char edit->Live saved latency,
   post-edit 12s request storm (/file, /render, /history), Done transition +
   stale-HTML flash check, and 38s idle WebSocket reconnect behavior. */
test("bench2 edit-save-done-idle metrics", async ({ page }) => {
  test.setTimeout(120_000);
  await login(page);
  const pid = await wikiId(page);
  const name = `bench2-${Date.now()}.md`;
  const initialBody = "# Bench2 Retro\n\n" + "Line of retro content for benchmark measurement.\n".repeat(40);
  const putRes = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent(name)}`, {
    data: initialBody,
    headers: { "Content-Type": "text/plain; charset=utf-8" },
  });
  expect(putRes.ok()).toBeTruthy();

  let reqFile = 0;
  let reqRender = 0;
  let reqHistory = 0;
  let wsConnects = 0;
  let wsClosedDuringIdle = 0;
  let measuringIdle = false;
  let counting = false;

  page.on("request", (req) => {
    if (!counting) return;
    const u = req.url();
    if (u.includes("/file?")) reqFile++;
    else if (u.includes("/render?")) reqRender++;
    else if (u.includes("/history?")) reqHistory++;
  });
  page.on("websocket", (ws) => {
    if (ws.url().includes("/ycollab")) {
      wsConnects++;
      ws.on("close", () => {
        if (measuringIdle) {
          wsClosedDuringIdle++;
        }
      });
    }
  });

  try {
    await page.goto(`/${pid}/${name}`);
    await expect(page.locator("#content h1")).toHaveText("Bench2 Retro");

    // 1. Edit entry
    reqFile = 0;
    reqRender = 0;
    reqHistory = 0;
    counting = true;
    const tEdit0 = Date.now();
    await page.click("#edit-btn");
    await expect(page.locator(".cm-host .cm-content")).toContainText("Bench2 Retro", { timeout: 15_000 });
    await page.waitForTimeout(300);
    const editEntryMs = Date.now() - tEdit0 - 300;
    const editEntryFileReqs = reqFile;

    // 2. Type 1 char -> measure until "Live · saved"
    reqFile = 0;
    reqRender = 0;
    reqHistory = 0;
    const cm = page.locator(".cm-host .cm-content");
    await cm.click();
    const tType0 = Date.now();
    await page.keyboard.type("X");
    await expect(page.locator('#editor-state[data-state="dirty"], #editor-state[data-state="saving"]')).toBeVisible({ timeout: 5_000 });
    await expect(page.locator('#editor-state[data-state="clean"]')).toBeVisible({ timeout: 20_000 });
    const editToSavedMs = Date.now() - tType0;

    // 3. Observe post-edit storm for 12s
    await page.waitForTimeout(12_000);
    const postEditFileReqs = reqFile;
    const postEditRenderReqs = reqRender;
    const postEditHistoryReqs = reqHistory;

    // 4. Done click -> view ready + stale flash check
    await page.evaluate(() => {
      const w = window as unknown as { staleFlash: boolean };
      w.staleFlash = false;
      const obs = new MutationObserver(() => {
        const el = document.querySelector("#content");
        if (el && (el.textContent || "").includes("Bench2 Retro") && !(el.textContent || "").includes("X")) {
          w.staleFlash = true;
        }
      });
      obs.observe(document.body, { subtree: true, childList: true, characterData: true });
    });
    const tDone0 = Date.now();
    await page.click("button:has-text('Done')");
    await expect(page.locator("#content")).toContainText("X", { timeout: 15_000 });
    const doneMs = Date.now() - tDone0;
    const staleFlash = await page.evaluate(() => (window as unknown as { staleFlash: boolean }).staleFlash);

    // 5. Re-enter Edit, wait for collab socket to become live, then idle 38s
    await page.click("#edit-btn");
    await expect(page.locator(".cm-host .cm-content")).toContainText("Bench2 Retro", { timeout: 15_000 });
    await expect(page.locator('#editor-state[data-collab="live"]')).toBeVisible({ timeout: 15_000 });
    wsClosedDuringIdle = 0;
    measuringIdle = true;
    const wsBeforeIdle = wsConnects;
    let offlineHits = 0;
    const idleDeadline = Date.now() + 38_000;
    while (Date.now() < idleDeadline) {
      const st = await page.locator("#editor-state").textContent().catch(() => "");
      if (st && st.toLowerCase().includes("offline")) {
        offlineHits++;
      }
      await page.waitForTimeout(500);
    }
    measuringIdle = false;
    const wsDuringIdleReconnects = wsConnects - wsBeforeIdle;

    console.log(
      `BENCH2B edit_entry_ms=${editEntryMs} edit_entry_file_reqs=${editEntryFileReqs} ` +
      `edit_to_saved_ms=${editToSavedMs} post12s_file=${postEditFileReqs} ` +
      `post12s_render=${postEditRenderReqs} post12s_history=${postEditHistoryReqs} ` +
      `done_ms=${doneMs} stale_flash=${staleFlash} idle38s_offline_polls=${offlineHits} ` +
      `idle38s_ws_reconnects=${wsDuringIdleReconnects} idle38s_ws_closes=${wsClosedDuringIdle}`
    );
  } finally {
    await page.request.post(`/api/p/${pid}/remove`, { data: { path: name } }).catch(() => {});
  }
});
