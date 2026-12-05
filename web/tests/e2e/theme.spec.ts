import { expect, test } from "@playwright/test";

import { openAnalytics, openReviews } from "./support";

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
      await openAnalytics(page);
      await expect(page.locator(".metric").first()).toHaveCSS(
        "box-shadow",
        "rgba(0, 0, 0, 0.4) 0px 1px 2px 0px",
      );
    }
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    await expect(page.locator(".kit-settings__sidebar")).toHaveCSS(
      "background-color",
      "rgb(12, 13, 16)",
    );
  });
}
