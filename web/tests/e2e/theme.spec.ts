import { expect, test, type Page } from "@playwright/test";

import { openAnalytics, openReviews } from "./support";

async function useDarkTheme(page: Page, hosted: boolean) {
  await page.addInitScript((useHost) => {
    localStorage.setItem("roborev-theme", "dark");
    if (useHost) Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
  }, hosted);
}

test("uses shared dark surfaces standalone", async ({ page }) => {
  await useDarkTheme(page, false);
  await openReviews(page);
  expect(
    await page
      .locator("html")
      .evaluate((element) =>
        getComputedStyle(element).getPropertyValue("--text-primary").trim(),
      ),
  ).toBe("#f2f2f4");
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(12, 13, 16)",
  );
  await expect(page.locator(".table-frame")).toHaveCSS(
    "background-color",
    "rgb(20, 21, 26)",
  );
});

test("uses the standalone dark sidebar color in Settings", async ({ page }) => {
  await useDarkTheme(page, false);
  await openReviews(page);
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await expect(page.locator(".kit-settings__sidebar")).toHaveCSS(
    "background-color",
    "rgb(12, 13, 16)",
  );
});

test("uses the host's Quiet theme", async ({ page }) => {
  await useDarkTheme(page, true);
  await openAnalytics(page);
  await expect(page.locator(".metric").first()).toHaveCSS(
    "box-shadow",
    "rgba(0, 0, 0, 0.4) 0px 1px 2px 0px",
  );
});
