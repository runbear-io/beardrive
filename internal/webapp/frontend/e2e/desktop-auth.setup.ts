import { test as setup, expect } from "@playwright/test";

// The desktop sidecar refuses every request without its launch token
// (cmd/bdrive/desktop_auth.go). Get in exactly as the Mac app's web view
// does: mint a one-time code with the bearer the shell holds, open
// /desktop/auth?code=…, and keep the HttpOnly cookie it sets. Every desktop
// harness runs with the same e2e token (desktop_auth_test.go), and cookies
// ignore ports, so one swap covers :8994–:8998.
const TOKEN = "e2e-desktop-token-0123456789abcdef0123456789";
export const DESKTOP_STATE = "e2e/.auth/desktop.json";

setup("desktop: swap a one-time code for the session cookie", async ({ page, request }) => {
  const app = "http://localhost:8994";
  expect((await request.get(`${app}/api/config`)).status()).toBe(401);
  const r = await request.post(`${app}/api/desktop/auth/code`, {
    headers: { Authorization: `Bearer ${TOKEN}` },
  });
  expect(r.ok()).toBeTruthy();
  const { code } = await r.json();
  await page.goto(`${app}/desktop/auth?code=${code}`);
  await expect(page).toHaveURL(`${app}/`);
  // Spent: the same URL a second time is refused.
  expect((await request.get(`${app}/desktop/auth?code=${code}`, { maxRedirects: 0 })).status()).toBe(401);
  await page.context().storageState({ path: DESKTOP_STATE });
});
