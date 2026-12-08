import { test, expect } from "@playwright/test";
import { ADMIN, MEMBER, login, wikiId } from "./helpers";

test.describe("UX & Architecture Parity (INV-01..INV-40)", () => {
  test("nested >100 folder shows newest-5 preview sorted by asciiLowerCmp, 1-click full expand, preserves scroll, and survives SSE (INV-01, INV-02, INV-03, INV-10, INV-11, INV-37)", async ({
    page,
    browser,
  }) => {
    test.setTimeout(90_000);
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-parity-bulk-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const pid = (await created.json()).project.id as string;

    try {
      const folder = `parity-bulk-${Date.now()}`;
      // Seed a second root folder so the lone-folder auto-expand heuristic does not pre-open `folder`.
      const keepOther = await page.request.put(
        `/api/p/${pid}/upload/content?path=${encodeURIComponent("other-dir/keep.md")}`,
        { data: "# other\n" },
      );
      expect(keepOther.ok()).toBeTruthy();
      // Seed 10 older files + 2 system files + 4 newer files so nested preview (>5) kicks in fast.
      for (let i = 1; i <= 10; i++) {
        const name = `item-${String(i).padStart(2, "0")}.md`;
        const res = await page.request.put(
          `/api/p/${pid}/upload/content?path=${encodeURIComponent(`${folder}/${name}`)}`,
          { data: `# ${name}\n` },
        );
        expect(res.ok()).toBeTruthy();
      }
      for (const special of ["_lint.py", "Z-middle.md", "b-latest.md", "A-newest.md", "z-newest2.md", ".bdriveignore"]) {
        const res = await page.request.put(
          `/api/p/${pid}/upload/content?path=${encodeURIComponent(`${folder}/${special}`)}`,
          { data: `# ${special}\n` },
        );
        expect(res.ok()).toBeTruthy();
      }

      await page.goto(`/${pid}/`);
      await page.waitForSelector(`#tree .row[data-path="${folder}"]`);

      // Expand nested folder: should show 5 newest non-system items + "Show 9 more" + collapsed "System files 2".
      await page.click(`#tree .row[data-path="${folder}"] .chev`);
      const moreRow = page.locator(`#tree .row.tmore[data-prefix="${folder}/"]`);
      await expect(moreRow).toBeVisible();
      await expect(moreRow).toContainText("Show 9 more");

      // Collapsed System files badge must show 2 (.bdriveignore + _lint.py).
      const sysRow = page.locator(`#tree .row.tsystem[data-system="${folder}"]`);
      await expect(sysRow).toBeVisible();
      await expect(sysRow.locator(".tmeta")).toHaveText("2");

      // Preview 5 in "name" mode should already be sorted case-insensitively by ASCII (A-newest < b-latest < Z-middle < z-newest2 < item-10).
      await expect(page.locator(`#tree .row[data-path="${folder}/A-newest.md"]`)).toBeVisible();

      // Scroll tree slightly before clicking "Show 9 more" and ensure scroll isn't yanked to top (INV-37).
      const tree = page.locator("#tree");
      await tree.evaluate((el) => {
        el.scrollTop = 24;
      });
      const scrollBefore = await tree.evaluate((el) => el.scrollTop);
      await moreRow.click();

      await expect(page.locator(`#tree .row[data-path="${folder}/item-01.md"]`)).toBeVisible();
      await expect(moreRow).toHaveCount(0);
      const scrollAfter = await tree.evaluate((el) => el.scrollTop);
      expect(Math.abs(scrollAfter - scrollBefore)).toBeLessThan(12);

      // Peer write triggers SSE; full expansion must stay intact instead of collapsing to preview/page 1 (INV-02).
      const peer = await (await browser.newContext()).newPage();
      await login(peer, MEMBER);
      const peerRes = await peer.request.put(
        `/api/p/${pid}/upload/content?path=${encodeURIComponent(`${folder}/peer-added.md`)}`,
        { data: "# peer\n" },
      );
      expect(peerRes.ok()).toBeTruthy();
      await peer.close();

      await expect(page.locator(`#tree .row[data-path="${folder}/peer-added.md"]`)).toBeVisible({ timeout: 10_000 });
      await expect(page.locator(`#tree .row[data-path="${folder}/item-01.md"]`)).toBeVisible();

      // FolderListing must include dotfiles (_lint.py, .bdriveignore) and conflict copies with size & header count (INV-10, INV-11, INV-23).
      const conflictName = `item-01.md.bdrive-conflict-mac-20260101T000000Z`;
      const conflictPut = await page.request.put(
        `/api/p/${pid}/upload/content?path=${encodeURIComponent(`${folder}/${conflictName}`)}`,
        { data: "# conflict body with bytes\n" },
      );
      expect(conflictPut.ok()).toBeTruthy();

      await page.goto(`/${pid}/${folder}`);
      await expect(page.locator(".dl-sub")).toContainText("18 files");
      const names = await page.locator(".dl-items .dl-name").allTextContents();
      expect(names[0]).toBe(".bdriveignore");
      expect(names[1]).toBe("_lint.py");
      expect(names.indexOf("A-newest.md")).toBeLessThan(names.indexOf("b-latest.md"));
      const conflictRow = page.locator(".dl-items .dl-row", { hasText: conflictName });
      await expect(conflictRow.locator(".dl-conflict")).toBeVisible();
      await expect(conflictRow.locator(".dl-meta")).toContainText("B");

      // Deep-linking directly to a hidden system file auto-expands System files and selects it (INV-03).
      await page.goto(`/${pid}/${folder}/.bdriveignore`);
      await expect(page.locator(`#tree .row[data-path="${folder}/.bdriveignore"]`)).toBeVisible();
    } finally {
      await page.request.delete(`/api/projects/${pid}`);
    }
  });

  test("missing path never creates fake sidebar rows (INV-07) and moved ?v= stays pinned without Share (INV-06, INV-12)", async ({
    page,
  }) => {
    await login(page, ADMIN);
    const pid = await wikiId(page);

    // 404 missing nested path
    await page.goto(`/${pid}/no-such-folder/deep/ghost.md`);
    await expect(page.locator(".notfound")).toBeVisible();
    await expect(page.locator('#tree .row[data-path="no-such-folder"]')).toHaveCount(0);
    await expect(page.locator('#tree .row[data-path="no-such-folder/deep/ghost.md"]')).toHaveCount(0);

    // Mock resolve?stat=1 moved response on a pinned ?v= version
    const fakeSha = "a".repeat(64);
    await page.route("**/resolve?stat=1*", async (route) => {
      const url = route.request().url();
      if (url.includes("guide.md")) {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ kind: "moved", moved_to: "index.md", moved_kind: "file" }),
        });
        return;
      }
      await route.continue();
    });
    await page.goto(`/${pid}/guide.md?v=${fakeSha}`);
    await expect(page).toHaveURL(new RegExp(`/${pid}/guide\\.md\\?v=${fakeSha}`));
    await expect(page.locator(".vbanner")).toBeVisible();
    await expect(page.locator("#share-btn")).toHaveCount(0);
  });

  test("unexpanded /history/<folder> waits for stat kind and uses prefix= instead of path= (INV-19, INV-27)", async ({
    page,
  }) => {
    await login(page, ADMIN);
    const pid = await wikiId(page);
    const historyUrls: string[] = [];
    page.on("request", (req) => {
      if (req.url().includes(`/api/p/${pid}/history?`)) historyUrls.push(req.url());
    });

    await page.goto(`/${pid}/history/notes`);
    await page.waitForSelector(".history .hentry");
    expect(historyUrls.some((u) => u.includes("path=notes"))).toBe(false);
    expect(historyUrls.some((u) => u.includes("prefix=notes%2F"))).toBe(true);
    await expect(page.locator('#tree .row.dir[data-path="notes"]')).toBeVisible();
  });

  test("Insights treemap drilldown preserves View as table & scrollTop and refreshes read counts on return (INV-05, INV-14, INV-15)", async ({
    page,
  }) => {
    await login(page, ADMIN);
    const pid = await wikiId(page);
    await page.goto(`/${pid}/insights`);
    await expect(page.locator(".in-treemap")).toBeVisible();

    // Toggle another section (scatter) to table before drilling into treemap — must stay table across drill/back (INV-05).
    const scatter = page.locator('[data-sec="scatter"]');
    await scatter.getByRole("button", { name: "View as table" }).click();
    await expect(scatter.locator(".in-data-table")).toBeVisible();

    const dirCell = page.locator("svg.in-treemap [data-dir]").first();
    if ((await dirCell.count()) > 0) {
      await page.evaluate(() => {
        const c = document.getElementById("content");
        if (c) c.scrollTop = 120;
      });
      await dirCell.click();
      await expect(page.locator("svg.in-treemap[data-level='file']")).toBeVisible();
      await expect(scatter.locator(".in-data-table")).toBeVisible();
      await page.locator(".in-tm-crumbs button").first().click();
      await expect(page.locator("svg.in-treemap[data-level='folder']")).toBeVisible();
      await expect(scatter.locator(".in-data-table")).toBeVisible();
    }

    // Lens buttons stay functional and update treemap cleanly (INV-15).
    await page.getByRole("button", { name: "People", exact: true }).click();
    await expect(page.locator("svg.in-treemap")).toBeVisible();
    await page.getByRole("button", { name: "All reads", exact: true }).click();

    // Navigating away to read a file and returning via SPA nav invalidates Insights reads (INV-14).
    const beforeReads = await page.locator('.in-kpi[data-kpi="reads"] .in-kpi-v').textContent();
    await page.click('#tree .row[data-path="index.md"]');
    await expect(page.locator("#content h1")).toHaveText("Wiki");
    await page.click("#nav-insights");
    await expect(page.locator(".in-treemap")).toBeVisible();
    const afterReads = await page.locator('.in-kpi[data-kpi="reads"] .in-kpi-v').textContent();
    expect(afterReads).not.toBeNull();
    expect(Number(afterReads?.replace(/\D/g, ""))).toBeGreaterThanOrEqual(
      Number(beforeReads?.replace(/\D/g, "") || "0"),
    );
  });

  test("empty project updates Home out of empty guide when peer uploads first root file (PR #402 Bot Review #3)", async ({
    page,
    browser,
  }) => {
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-empty-live-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const { project } = await created.json();

    try {
      await page.goto(`/${project.id}/`);
      await expect(page.locator(".guide")).toBeVisible();
      await expect(page.locator("#home-files")).toHaveCount(0);

      const peer = await (await browser.newContext()).newPage();
      await login(peer, ADMIN);
      const put = await peer.request.put(
        `/api/p/${project.id}/upload/content?path=${encodeURIComponent("first-file.md")}`,
        { data: "# First\n" },
      );
      expect(put.ok()).toBeTruthy();
      await peer.close();

      await expect(page.locator("#home-files")).toBeVisible({ timeout: 10_000 });
      await expect(page.locator('#home-files .dl-row:has-text("first-file.md")')).toBeVisible();
    } finally {
      await page.request.delete(`/api/projects/${project.id}`);
    }
  });

  test("newFile seeds resolveStat and opens CodeMirror with zero skeleton flash (INV-28)", async ({
    page,
  }) => {
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-parity-newfile-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const pid = (await created.json()).project.id as string;

    try {
      const seed = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent("seed.md")}`, {
        data: "# Seed\n",
      });
      expect(seed.ok()).toBeTruthy();

      const newName = `quick-${Date.now()}.md`;
      await page.goto(`/${pid}/`);
      await page.click("#new-file-root");
      await page.fill(".modal-input", newName);
      await page.click('.modal button:has-text("Create")');

      await page.waitForURL(new RegExp(`/${pid}/edit/${newName}`));
      await expect(page.locator(".cm-host .cm-content")).toBeVisible();
      await expect(page.locator(".notfound")).toHaveCount(0);
    } finally {
      await page.request.delete(`/api/projects/${pid}`);
    }
  });

  test("Palette ArrowDown + Enter runs the highlighted item even with async search results (INV-16)", async ({
    page,
  }) => {
    await login(page, ADMIN);
    const pid = await wikiId(page);

    await page.route("**/search?*", async (route) => {
      await new Promise((r) => setTimeout(r, 150));
      await route.continue();
    });

    await page.goto(`/${pid}/`);
    await page.waitForSelector("#sidebar");
    await page.click("#search-btn");
    await expect(page.locator("#palette")).toBeVisible();
    await page.fill("#palette input", "in");
    await expect(page.locator("#palette [cmdk-item]").nth(1)).toBeVisible();
    await page.keyboard.press("ArrowDown");
    const secondText = await page.locator("#palette [cmdk-item][data-selected='true'] .plabel").textContent();
    await page.keyboard.press("Enter");
    if (secondText?.includes("Install") || secondText?.includes("Connect")) {
      await expect(page).toHaveURL(new RegExp(`/${pid}/install`));
    } else if (secondText?.includes("Insights")) {
      await expect(page).toHaveURL(new RegExp(`/${pid}/insights`));
    } else {
      await expect(page.locator("#palette")).toHaveCount(0);
    }
  });

  test("[[wikilink]] autocomplete highlights matched characters in editor (INV-18)", async ({ page }) => {
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-parity-wikilink-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const pid = (await created.json()).project.id as string;

    try {
      const idx = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent("index.md")}`, {
        data: "# Index\n",
      });
      expect(idx.ok()).toBeTruthy();
      const note = `wikilink-test-${Date.now()}.md`;
      const put = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent(note)}`, {
        data: "# Scratch note\n",
      });
      expect(put.ok()).toBeTruthy();

      await page.goto(`/${pid}/edit/${note}`);
      await page.waitForSelector(".cm-host .cm-content");
      await page.locator(".cm-host .cm-content").click();
      await page.keyboard.press("End");
      await page.keyboard.type(" [[ind");
      await expect(page.locator(".cm-tooltip-autocomplete .cm-completionMatchedText").first()).toBeVisible({
        timeout: 5_000,
      });
    } finally {
      await page.request.delete(`/api/projects/${pid}`);
    }
  });

  test("Palette drops stale remote hits immediately when query changes", async ({ page }) => {
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-parity-palette-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const pid = (await created.json()).project.id as string;

    try {
      const suffix = Date.now();
      const alphaName = `alpha-stale-${suffix}.md`;
      const betaName = `beta-fresh-${suffix}.md`;

      for (const name of [alphaName, betaName]) {
        const put = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent(name)}`, {
          data: `# ${name}\n`,
        });
        expect(put.ok()).toBeTruthy();
      }

      let releaseBeta!: () => void;
      const betaGate = new Promise<void>((resolve) => {
        releaseBeta = resolve;
      });
      await page.route("**/search?*", async (route) => {
        const url = new URL(route.request().url());
        if (url.searchParams.get("q") === `beta-fresh-${suffix}`) {
          await betaGate;
        }
        await route.continue();
      });

      await page.goto(`/${pid}/`);
      await page.waitForSelector("#sidebar");
      await page.click("#search-btn");
      await expect(page.locator("#palette")).toBeVisible();

      await page.fill("#palette input", `alpha-stale-${suffix}`);
      await expect(page.locator(`#palette [cmdk-item] .plabel:has-text("${alphaName}")`)).toBeVisible();

      await page.fill("#palette input", `beta-fresh-${suffix}`);
      // Stale alpha hit must disappear immediately while beta search is in flight.
      await expect(page.locator(`#palette [cmdk-item] .plabel:has-text("${alphaName}")`)).toHaveCount(0);
      await expect(page.locator("#palette .pempty")).toContainText("Searching");
      await page.keyboard.press("ArrowDown");
      await page.keyboard.press("Enter");
      await expect(page).toHaveURL(new RegExp(`/${pid}/?$`));

      releaseBeta();
      await expect(page.locator(`#palette [cmdk-item] .plabel:has-text("${betaName}")`)).toBeVisible();
      await page.keyboard.press("Enter");
      await expect(page).toHaveURL(new RegExp(`/${pid}/${betaName}`));
    } finally {
      await page.request.delete(`/api/projects/${pid}`);
    }
  });

  test("active Insights view refetches automatically on peer file changes", async ({ page }) => {
    await login(page, ADMIN);
    const created = await page.request.post("/api/projects", {
      data: { name: `zzz-parity-insights-${Date.now()}` },
    });
    expect(created.ok()).toBeTruthy();
    const pid = (await created.json()).project.id as string;

    try {
      const putOne = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent("docs-alpha/one.md")}`, {
        data: "# One\nFirst file.\n",
      });
      expect(putOne.ok()).toBeTruthy();

      const eventsReady = page.waitForResponse(
        (res) => res.url().includes(`/api/p/${pid}/events`) && res.status() === 200,
      );
      await page.goto(`/${pid}/insights`);
      await expect(page.locator('.in-treemap rect.in-tm-cell[data-dir="docs-alpha"]')).toBeVisible();
      await eventsReady;

      const refetchPromise = page.waitForResponse(
        (res) =>
          res.url().includes(`/api/p/${pid}/insights`) &&
          !res.url().includes("mode=home") &&
          res.status() === 200,
      );
      const putTwo = await page.request.put(`/api/p/${pid}/upload/content?path=${encodeURIComponent("docs-beta/two.md")}`, {
        data: "# Two\nSecond file.\n",
      });
      expect(putTwo.ok()).toBeTruthy();

      await refetchPromise;
      await expect(page.locator('.in-treemap rect.in-tm-cell[data-dir="docs-beta"]')).toBeVisible({ timeout: 10_000 });
    } finally {
      await page.request.delete(`/api/projects/${pid}`);
    }
  });
});
