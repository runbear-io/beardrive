import { test, expect } from "@playwright/test";
import http from "node:http";

// Cookies ignore ports, and to SameSite every 127.0.0.1 port is one site: a
// synced markdown image on another loopback port would carry the desktop
// session cookie to whatever listens there — another local user's process,
// the exact caller the token exists to stop. The sidecar's CSP keeps every
// subresource on its own origin (or https:/data:/blob:). notes/probe.md is
// seeded by e2e_desktop_test.go with ![](http://127.0.0.1:8979/leak.png).
const HUB_ID = "11111111-2222-4333-8444-555555555555";
// The app's own host: the cookie is set for 127.0.0.1, exactly as in the
// Mac app, so a request to 127.0.0.1:8979 is one the browser WOULD send it on.
const APP = "http://127.0.0.1:8994";
const TOKEN = "e2e-desktop-token-0123456789abcdef0123456789";

test("an image on another loopback port is never fetched (no cookie leak)", async ({ page, request }) => {
  const hits: string[] = [];
  const squatter = http.createServer((req, res) => {
    hits.push(`${req.url} cookie=${req.headers.cookie ? "yes" : "no"}`);
    res.writeHead(200, { "Content-Type": "image/png" });
    res.end();
  });
  await new Promise<void>((ok) => squatter.listen(8979, "127.0.0.1", ok));
  try {
    const violations: string[] = [];
    page.on("console", (m) => {
      if (/Content Security Policy/i.test(m.text())) violations.push(m.text());
    });
    const { code } = await (
      await request.post(`${APP}/api/desktop/auth/code`, { headers: { Authorization: `Bearer ${TOKEN}` } })
    ).json();
    await page.goto(`${APP}/desktop/auth?code=${code}`);
    await page.goto(`${APP}/${HUB_ID}/notes/probe.md`);
    await expect(page.getByRole("heading", { name: "Probe" })).toBeVisible();
    await expect(page.locator('img[alt="probe"]')).toHaveCount(1);
    await page.waitForTimeout(1000);
    expect(hits).toEqual([]);
    expect(violations.join("\n")).toContain("127.0.0.1:8979");
  } finally {
    await new Promise((ok) => squatter.close(ok));
  }
});
