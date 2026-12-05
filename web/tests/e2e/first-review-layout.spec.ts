import { expect, test, type Page } from "@playwright/test";

// Show the first-run view with no review agent: no jobs, and a daemon that
// reports no usable agent.
async function openNoAgentReviews(page: Page): Promise<void> {
  await page.route(/\/api\/jobs(\?|$)/, async (route) => {
    const response = await route.fetch();
    const json = (await response.json()) as Record<string, unknown>;
    json.jobs = [];
    json.has_more = false;
    if (json.stats && typeof json.stats === "object") {
      json.stats = Object.fromEntries(
        Object.keys(json.stats).map((key) => [key, 0]),
      );
    }
    await route.fulfill({ response, json });
  });
  await page.route(/\/api\/status(\?|$)/, async (route) => {
    const response = await route.fetch();
    const json = (await response.json()) as Record<string, unknown>;
    json.review_agents_available = false;
    await route.fulfill({ response, json });
  });
  await page.goto("/reviews");
  const warning = page.getByText("Reviews can't run yet");
  const login = page.getByLabel("Daemon token");
  await expect(warning.or(login)).toBeVisible();
  if (await login.isVisible()) {
    const token = process.env.ROBOREV_E2E_TOKEN;
    if (!token) throw new Error("browser test token is not configured");
    await login.fill(token);
    await page.getByRole("button", { name: "Connect" }).click();
  }
  await expect(warning).toBeVisible();
  await page.evaluate(() => document.fonts.ready);
}

function explanationLines(page: Page): Promise<number> {
  return page.locator(".warning-copy p").evaluate((node) => {
    const lineHeight = Number.parseFloat(getComputedStyle(node).lineHeight);
    return Math.round(node.getBoundingClientRect().height / lineHeight);
  });
}

for (const width of [1280, 760, 650]) {
  test(`keeps the no-agent explanation on one line at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 800 });
    await openNoAgentReviews(page);
    expect(await explanationLines(page)).toBe(1);
  });
}
