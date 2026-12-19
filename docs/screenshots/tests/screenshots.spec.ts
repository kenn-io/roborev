import { expect, test, type Page } from "@playwright/test";
import { join } from "node:path";

import { findFirstFailingJob } from "./review-selection";

const outputDir = process.env.SCREENSHOT_DIR ?? "/output";
const setupOrigin = process.env.ROBOREV_SCREENSHOT_SETUP_ORIGIN;

// Relative times such as "3d ago" and the analytics window are measured from
// this fixed instant so every capture of a corpus renders identically.
const rawScreenshotNow = process.env.ROBOREV_SCREENSHOT_NOW;
if (!rawScreenshotNow) {
  throw new Error("ROBOREV_SCREENSHOT_NOW is required");
}
const screenshotNow = new Date(rawScreenshotNow);
if (Number.isNaN(screenshotNow.getTime())) {
  throw new Error(`Invalid ROBOREV_SCREENSHOT_NOW: ${rawScreenshotNow}`);
}

async function waitForVisualStability(page: Page): Promise<void> {
  await page.evaluate(async () => {
    await document.fonts.ready;
    for (const animation of document.getAnimations({ subtree: true })) {
      const iterations = animation.effect?.getComputedTiming().iterations;
      if (iterations !== Infinity) {
        animation.finish();
      }
    }
    await new Promise<void>((resolve) =>
      requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
    );
  });
}

test("review workspace with an open finding", async ({ page }) => {
  await page.clock.setFixedTime(screenshotNow);
  // The documentation shows a working installation, so fail the capture
  // rather than publish a header that says no review agent can run. The
  // header shows "Connected" until the first status arrives, so read the
  // daemon's answer from that response instead.
  const firstStatus = page.waitForResponse(
    (response) => new URL(response.url()).pathname === "/api/status",
  );
  await page.goto("/reviews");
  const status = await (await firstStatus).json();
  expect(
    status.review_agents_available,
    "daemon reports no review agent; check the /repos/roborev checkout",
  ).toBe(true);

  const jobs = page.getByRole("region", { name: "Review jobs" });
  await expect(jobs).toBeVisible();
  const failingJob = await findFirstFailingJob(page);
  await failingJob.click();

  await expect(
    page.getByRole("region", { name: "Review details" }),
  ).toBeVisible();
  await expect(
    page.locator('.review-content[data-markdown-state="ready"]'),
  ).toBeVisible();
  await expect(page.locator(".response-list").first()).toBeVisible();
  await expect(page.getByTitle("Connected", { exact: true })).toBeVisible();
  await waitForVisualStability(page);

  await page.screenshot({
    path: join(outputDir, "web-ui.png"),
    type: "png",
    animations: "disabled",
  });
});

test("analytics workspace", async ({ page }) => {
  await page.clock.setFixedTime(screenshotNow);
  await page.goto("/analytics");

  await expect(
    page.getByRole("heading", { name: "Review analytics" }),
  ).toBeVisible();
  const metricGrid = page.locator(".metric-grid");
  const emptyState = page.getByRole("heading", {
    name: "No reviews in this range",
  });
  await expect(metricGrid.or(emptyState)).toBeVisible();
  if (await emptyState.isVisible()) {
    await page.goto("/analytics?range=all");
    await expect(metricGrid).toBeVisible();
  }
  await expect(
    page.getByRole("img", { name: "Logical reviews over time" }),
  ).toBeVisible();
  await expect(page.getByText("Updated just now")).toBeVisible();
  await expect
    .poll(async () =>
      page.locator(".chart svg").evaluateAll((svgs) => {
        if (svgs.length < 4) return false;
        return svgs.every((svg) => Number(svg.getAttribute("width")) > 0);
      }),
    )
    .toBe(true);
  await waitForVisualStability(page);

  await page.screenshot({
    path: join(outputDir, "web-analytics.png"),
    type: "png",
    animations: "disabled",
  });
});

test("first-run setup workspace", async ({ page }) => {
  if (!setupOrigin) {
    throw new Error("ROBOREV_SCREENSHOT_SETUP_ORIGIN is required");
  }
  await page.clock.setFixedTime(screenshotNow);
  const firstStatus = page.waitForResponse(
    (response) => new URL(response.url()).pathname === "/api/status",
  );
  await page.goto(`${setupOrigin}/reviews`);
  const status = await (await firstStatus).json();
  expect(
    status.review_agents_available,
    "setup daemon reports no manual review agent",
  ).toBe(true);
  expect(
    status.automatic_review_agents_available,
    "setup daemon reports no automatic review agent",
  ).toBe(true);

  await expect(
    page.getByRole("heading", { name: "Set up automatic reviews" }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Add repository" }),
  ).toBeVisible();
  await expect(page.getByTitle("Connected", { exact: true })).toBeVisible();
  await waitForVisualStability(page);

  await page.screenshot({
    path: join(outputDir, "web-setup.png"),
    type: "png",
    animations: "disabled",
  });
});
