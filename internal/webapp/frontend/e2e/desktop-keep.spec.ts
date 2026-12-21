import { test, expect } from "@playwright/test";
import { expectToast } from "./helpers";

// Keep on this Mac and Free up space (v2 e4), against the TestE2EDesktop
// harness. archive/keep.txt starts on the (fake) hub only; the mount is lazy.

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const FILE = "archive/keep.txt";

test.use({ viewport: { width: 1280, height: 850 } });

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
  await expect(free).toHaveCount(0); // nothing on this Mac to free

  // Keep: pinned and downloaded now.
  await keep.click();
  await expect(pill).toHaveText("Kept on this Mac");
  await expect(keep).toHaveAttribute("aria-pressed", "true");
  expect(await absent()).toEqual([]);

  // A kept file is not freed, and the app says why in its own words.
  await free.click();
  await expectToast(page, "turn off Keep on this Mac first");
  await expect(pill).toHaveText("Kept on this Mac");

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

test("Keep and Free refuse a path outside the project", async ({ request }) => {
  for (const route of ["keep", "free"]) {
    const r = await request.post(`/api/desktop/p/${HUB_ID}/${route}`, {
      headers: { "X-Bdrive-Desktop": "1" },
      data: { path: "../../etc/passwd", keep: true },
    });
    expect(r.status()).toBe(400);
  }
});
