import { expect, test } from "@playwright/test";
import { join } from "node:path";

import { findFirstFailingJob } from "./review-selection";

const outputDir = process.env.SCREENSHOT_DIR ?? "/output";
const setupOrigin = process.env.ROBOREV_SCREENSHOT_SETUP_ORIGIN;

// Relative times such as "3d ago" are measured from this instant when set, so
// a corpus renders the same way on every capture date.
const screenshotNow = process.env.ROBOREV_SCREENSHOT_NOW;

test("review workspace with an open finding", async ({ page }) => {
  if (screenshotNow) {
    await page.clock.setFixedTime(new Date(screenshotNow));
  }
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
  await expect(page.locator(".review-content")).toBeVisible();
  await page.waitForTimeout(750);
  await expect(page.getByTitle("Connected", { exact: true })).toBeVisible();

  await page.screenshot({
    path: join(outputDir, "web-ui.png"),
    type: "png",
    animations: "disabled",
  });
});

test("analytics workspace", async ({ page }) => {
  if (screenshotNow) {
    await page.clock.setFixedTime(new Date(screenshotNow));
  }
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
  await page.waitForTimeout(750);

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
  if (screenshotNow) {
    await page.clock.setFixedTime(new Date(screenshotNow));
  }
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
  await page.waitForTimeout(750);
  await expect(page.getByTitle("Connected", { exact: true })).toBeVisible();

  await page.screenshot({
    path: join(outputDir, "web-setup.png"),
    type: "png",
    animations: "disabled",
  });
});
