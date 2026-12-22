import { test, expect } from "@playwright/test";

// Keep on this Mac and Free up space (v2 e4), against the TestE2EDesktop
// harness. archive/keep.txt starts on the (fake) hub only; the mount is lazy.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const FILE = "archive/keep.txt";

// 1200px: the width a normal Mac window opens at, where the top bar first
// drops labels. The file's state must survive that cut — it is the only
// place the page says whether the file is on this Mac.
test.use({ viewport: { width: 1200, height: 850 } });

test("keep a file, free it, and open it again", async ({ page, request }) => {
  expect((await (await request.get("/api/config")).json()).keepFree).toBe(true);
  const absent = async () =>
    (await (await request.get(`/api/desktop/p/${HUB_ID}/absent?prefix=archive`)).json()).absent;
  const pill = page.locator(".sync-pill");
  const keep = page.locator("#keep-btn");
  const free = page.locator("#free-btn");

  await page.goto(`/${HUB_ID}/${FILE}`);
  await expect(page.getByText("keep me on this Mac, or free me")).toBeVisible();
  await expect(pill).toHaveText("On hub");
  await expect(pill).toBeVisible();
  await expect(free).toHaveCount(0); // nothing on this Mac to free

  // Keep: pinned and downloaded now.
  await keep.click();
  await expect(pill).toHaveText("Kept on this Mac");
  await expect(keep).toHaveAttribute("aria-pressed", "true");
  expect(await absent()).toEqual([]);

  // A kept file can't be freed, so Free is off — and says why — rather than
  // offering a click that only answers with an error.
  await expect(pill).toBeVisible();
  await expect(free).toBeDisabled();
  await expect(free).toHaveAttribute("title", /Turn off Keep on this Mac first/);
  await expect(free).toHaveAccessibleName("Free up space");

  // Stop keeping it, then free it: back on the hub only.
  await keep.click();
  await expect(pill).toHaveText("On this Mac");
  await expect(keep).toHaveAttribute("aria-pressed", "false");
  await free.click();
  await expect(pill).toHaveText("On hub");
  expect(await absent()).toEqual([FILE]);
  await expect(page.getByText("keep me on this Mac, or free me")).toBeVisible(); // still readable

  // Open again: on this Mac once more.
  await page.locator("#open-btn").click();
  await expect(pill).toHaveText("On this Mac");
  expect(await absent()).toEqual([]);
});

test("a narrow window still shows the file's state and names its icon buttons", async ({ page }) => {
  await page.setViewportSize({ width: 800, height: 850 });
  await page.goto(`/${HUB_ID}/${FILE}`);
  await expect(page.getByText("keep me on this Mac, or free me")).toBeVisible();
  await expect(page.locator(".sync-pill")).toBeVisible();
  for (const [id, name] of [["#open-btn", "Open"], ["#reveal-btn", "Reveal in Finder"], ["#keep-btn", "Keep on this Mac"]]) {
    await expect(page.locator(id)).toHaveAccessibleName(name);
  }
});

// 901-1050px with the sidebar open is the tightest band: the crumb row gets
// ~65-115px. toBeVisible passes on a pill painted over by the breadcrumb, so
// this checks the boxes themselves, in every state the pill can be in: it
// sits whole inside the crumb row and the filename's visible box ends before
// it starts.
for (const width of [950, 1000]) {
  test(`at ${width}px with the sidebar open the state pill and the filename don't overlap`, async ({ page, request }) => {
    const post = (route: string, data: object) =>
      request.post(`/api/desktop/p/${HUB_ID}/${route}`, { headers: { "X-Bdrive-Desktop": "1" }, data: { path: FILE, ...data } });
    const states: [string, () => Promise<unknown>][] = [
      ["On hub", async () => { await post("keep", { keep: false }); await post("free", {}); }],
      ["On this Mac", () => post("keep", { keep: false })],
      ["Kept on this Mac", () => post("keep", { keep: true })],
    ];
    await page.setViewportSize({ width, height: 850 });
    for (const [label, set] of states) {
      // "On this Mac" from "On hub" needs the bytes back: keep, then unkeep.
      if (label === "On this Mac") await post("keep", { keep: true });
      await set();
      await page.goto(`/${HUB_ID}/${FILE}`);
      await expect(page.getByText("keep me on this Mac, or free me")).toBeVisible();
      await expect(page.locator("#sidebar")).toBeVisible();
      const pill = page.locator("#crumb > .sync-pill");
      await expect(pill).toHaveText(label);
      const [p, c, last] = await Promise.all([
        pill.boundingBox(),
        page.locator("#crumb").boundingBox(),
        page.locator("#crumb .crumb-last").boundingBox(),
      ]);
      expect(p && c && last, label).toBeTruthy();
      expect(p!.x, label).toBeGreaterThanOrEqual(c!.x - 0.5);
      expect(p!.x + p!.width, label).toBeLessThanOrEqual(c!.x + c!.width + 0.5);
      expect(await pill.evaluate((el) => el.scrollWidth <= el.clientWidth + 1), label).toBe(true);
      const crumbsRight = await page.locator("#crumb .crumbs").evaluate((el) => el.getBoundingClientRect().right);
      expect(Math.min(last!.x + last!.width, crumbsRight), label).toBeLessThanOrEqual(p!.x + 0.5);
    }
    await post("keep", { keep: false });
  });
}

test("Keep and Free refuse a path outside the project", async ({ request }) => {
  for (const route of ["keep", "free"]) {
    const r = await request.post(`/api/desktop/p/${HUB_ID}/${route}`, {
      headers: { "X-Bdrive-Desktop": "1" },
      data: { path: "../../etc/passwd", keep: true },
    });
    expect(r.status()).toBe(400);
  }
});

// UX round 4: at <=900px the pencil hid itself (phone rule) while the 1050px
// rule hid the word because a pencil was in the DOM, leaving an empty box; and
// the filename, the crumb's only flexible segment, shrank to nothing first.
for (const width of [800, 900, 1000]) {
  test(`at ${width}px Edit shows a word or a pencil and the filename stays readable`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await page.goto(`/${HUB_ID}/index.md`);
    await expect(page.locator("#crumb > .sync-pill.file-state")).toBeVisible();
    const edit = page.locator("#edit-btn");
    await expect(edit).toBeVisible();
    const shown = await edit.evaluate((el) =>
      [...el.querySelectorAll("svg, .lbl-keep, .lbl")].some((c) => {
        const r = c.getBoundingClientRect();
        return r.width > 4 && getComputedStyle(c).display !== "none" && getComputedStyle(c).visibility !== "hidden";
      }),
    );
    expect(shown, "Edit button has a visible word or icon").toBe(true);
    const name = await page.locator("#crumb .crumb-last").boundingBox();
    expect(name?.width ?? 0, "filename width").toBeGreaterThanOrEqual(30);
  });
}

// ...and with folders in front of it: the earlier crumbs are fixed-width, so
// the filename used to be the only thing that gave up room.
for (const width of [800, 950]) {
  test(`at ${width}px a nested file's name stays readable`, async ({ page }) => {
    await page.setViewportSize({ width, height: 850 });
    await page.goto(`/${HUB_ID}/notes/plan.md`);
    await expect(page.locator("#crumb > .sync-pill.file-state")).toBeVisible();
    const name = await page.locator("#crumb .crumb-last").boundingBox();
    expect(name?.width ?? 0, "filename width").toBeGreaterThanOrEqual(30);
  });
}

test("Free up space is off on a small file, and says why (small files always stay)", async ({ page, request }) => {
  // The harness's lazy threshold is 1 byte, so a 1-byte file is "small":
  // the sidecar always refuses to free it (syncer/free.go). Offering the
  // button only to answer with a red error read as "something broke"
  // (UX round 5).
  // Keep then un-keep puts it on this Mac without a pin, the state Free is for.
  for (const keep of [true, false]) {
    const r = await request.post(`/api/desktop/p/${HUB_ID}/keep`, {
      headers: { "X-Bdrive-Desktop": "1" },
      data: { path: "drafts/tiny.txt", keep },
    });
    expect(r.ok()).toBeTruthy();
  }
  await page.goto(`/${HUB_ID}/drafts/tiny.txt`);
  const free = page.locator("#free-btn");
  await expect(free).toBeVisible();
  await expect(free).toBeDisabled();
  await expect(free).toHaveAttribute("title", /Small files .*always stay on this Mac/);
  await expect(free).toHaveAccessibleName("Free up space");
});
