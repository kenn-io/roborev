import { expect, test } from "@playwright/test";

import { openReviews } from "./support";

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
    if (hosted)
      await expect(page.locator("html")).toHaveAttribute(
        "data-kit-theme",
        "quiet",
      );
    await expect(page.locator("body")).toHaveCSS(
      "background-color",
      "rgb(12, 13, 16)",
    );
    await expect(page.locator(".table-frame")).toHaveCSS(
      "background-color",
      "rgb(20, 21, 26)",
    );
    expect(
      await page
        .locator("html")
        .evaluate((element) =>
          getComputedStyle(element).getPropertyValue("--series-1").trim(),
        ),
    ).toBe("#3987e5");
  });
}

test("keeps the light page color with Quiet", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("roborev-theme", "light");
    Object.assign(globalThis, { __KIT_UI_HOST_THEME__: "quiet" });
  });
  await openReviews(page);
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(247, 248, 250)",
  );
});
