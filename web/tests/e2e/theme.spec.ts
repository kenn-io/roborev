import { expect, test } from "@playwright/test";

import { openAnalytics, openReview, openReviews } from "./support";

for (const hosted of [false, true]) {
  test(`uses shared dark surfaces ${hosted ? "with Quiet" : "standalone"}`, async ({
    page,
  }) => {
    await page.addInitScript((useHost) => {
      localStorage.setItem("roborev-theme", "dark");
      if (useHost)
        Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
    }, hosted);
    await openReviews(page);
    if (hosted) {
      await expect(page.locator("html")).toHaveAttribute(
        "data-kit-theme",
        "quiet",
      );
    }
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
    if (hosted) {
      await expect(
        page.getByRole("button", { name: "Release notes" }),
      ).toHaveCSS("box-shadow", "none");
      await openReview(page, 52);
      await expect(page.locator(".kit-copy-btn").first()).toHaveCSS(
        "box-shadow",
        "none",
      );
      await openAnalytics(page);
      await expect(page.locator(".chart-grid .kit-card").first()).toHaveCSS(
        "background-color",
        "rgb(20, 21, 26)",
      );
    }
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    await expect(page.locator(".kit-settings__sidebar")).toHaveCSS(
      "background-color",
      "rgb(12, 13, 16)",
    );
  });
}
