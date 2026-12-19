import { expect, test, type Page } from "@playwright/test";

import { openAnalytics, openReviews } from "./support";

interface ThemeInitOptions {
  mode: "light" | "dark";
  highContrast?: boolean;
  hostTheme?: string;
  hostChoice?:
    | string
    | {
        name: string;
        tokens: {
          light: Record<string, string>;
          dark: Record<string, string>;
        };
      };
}

async function initThemeOptions(page: Page, options: ThemeInitOptions) {
  await page.addInitScript((config) => {
    localStorage.setItem("roborev-theme", config.mode);
    if (config.highContrast) {
      localStorage.setItem("roborev-theme-high-contrast", "true");
    }
    if (config.hostTheme) {
      Object.assign(globalThis, { __KIT_UI_HOST_THEME__: config.hostTheme });
    }
    if (config.hostChoice) {
      const choice = config.hostChoice;
      Object.assign(globalThis, {
        __KIT_UI_HOST_THEME_CHOICE__: {
          subscribe(run: (value: unknown) => void) {
            run(choice);
            return () => {};
          },
        },
      });
    }
  }, options);
}

async function readRootToken(page: Page, token: string): Promise<string> {
  return page
    .locator("html")
    .evaluate(
      (element, name) =>
        getComputedStyle(element).getPropertyValue(name).trim(),
      token,
    );
}

test("uses app light palette standalone", async ({ page }) => {
  await initThemeOptions(page, { mode: "light" });
  await openReviews(page);
  expect(await readRootToken(page, "--text-primary")).toBe("#1b1f24");
  expect(await readRootToken(page, "--accent-blue")).toBe("#0061d5");
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(247, 248, 250)",
  );
  await expect(page.locator(".table-frame")).toHaveCSS(
    "background-color",
    "rgb(255, 255, 255)",
  );
});

test("uses shared dark surfaces standalone", async ({ page }) => {
  await initThemeOptions(page, { mode: "dark" });
  await openReviews(page);
  expect(await readRootToken(page, "--text-primary")).toBe("#f2f2f4");
  expect(await readRootToken(page, "--accent-blue")).toBe("#4d9cff");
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
  await initThemeOptions(page, { mode: "dark" });
  await openReviews(page);
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await expect(page.locator(".kit-settings__sidebar")).toHaveCSS(
    "background-color",
    "rgb(12, 13, 16)",
  );
});

test("keeps high contrast above app token overrides", async ({ page }) => {
  await initThemeOptions(page, { mode: "light", highContrast: true });
  await openReviews(page);
  await expect(page.locator("body")).toHaveCSS("color", "rgb(0, 0, 0)");
  expect(await readRootToken(page, "--accent-blue")).toBe("#0a47c2");

  await page.evaluate(() => {
    document.documentElement.classList.add("dark");
  });
  await expect(page.locator("body")).toHaveCSS("color", "rgb(255, 255, 255)");
  expect(await readRootToken(page, "--accent-blue")).toBe("#8ab8ff");
});

test("uses the host's Quiet dark palette", async ({ page }) => {
  await initThemeOptions(page, { mode: "dark", hostTheme: "quiet" });
  await openAnalytics(page);
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(21, 22, 24)",
  );
  const metricCard = page.locator(".kit-metric-card__surface").first();
  expect(await readRootToken(page, "--bg-surface")).toBe("#1c1d20");
  await expect(metricCard).toHaveCSS("background-color", "rgb(33, 34, 38)");
  expect(await readRootToken(page, "--text-primary")).toBe("#ececee");
  await expect(metricCard).toHaveCSS(
    "box-shadow",
    "rgba(0, 0, 0, 0.4) 0px 1px 2px 0px",
  );
});

test("applies a live named workspace theme from an embedding host", async ({
  page,
}) => {
  await initThemeOptions(page, { mode: "light", hostChoice: "manila" });
  await openReviews(page);
  await expect(page.locator("html")).toHaveAttribute(
    "data-kit-theme",
    "manila",
  );
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(235, 230, 218)",
  );
  expect(await readRootToken(page, "--accent-blue")).toBe("#22508f");
});

test("lets host token maps override app retuning while high contrast still wins", async ({
  page,
}) => {
  const hostTheme = {
    name: "harbor",
    tokens: {
      light: {
        "--bg-primary": "#e9eef2",
        "--text-primary": "#102030",
        "--accent-blue": "#123456",
      },
      dark: {
        "--bg-primary": "#1a2128",
        "--text-primary": "#eef1f4",
        "--accent-blue": "#77aaff",
      },
    },
  };

  await initThemeOptions(page, { mode: "light", hostChoice: hostTheme });
  await openReviews(page);
  await expect(page.locator("html")).toHaveAttribute(
    "data-kit-theme",
    "harbor",
  );
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(233, 238, 242)",
  );
  expect(await readRootToken(page, "--text-primary")).toBe("#102030");
  expect(await readRootToken(page, "--accent-blue")).toBe("#123456");

  await page.evaluate(() => {
    document.documentElement.classList.add("dark");
  });
  await expect(page.locator("body")).toHaveCSS(
    "background-color",
    "rgb(26, 33, 40)",
  );
  expect(await readRootToken(page, "--text-primary")).toBe("#eef1f4");
  expect(await readRootToken(page, "--accent-blue")).toBe("#77aaff");

  await page.evaluate(() => {
    document.documentElement.classList.add("high-contrast");
  });
  await expect(page.locator("body")).toHaveCSS("color", "rgb(255, 255, 255)");
  expect(await readRootToken(page, "--accent-blue")).toBe("#8ab8ff");
});

test("preserves kit-ui touch typography scale", async ({ page }) => {
  await initThemeOptions(page, { mode: "light" });
  await openReviews(page);
  await expect(page.locator("body")).toHaveCSS("font-size", "13px");

  await page.evaluate(() => {
    document.documentElement.classList.add("kit-type-touch");
  });
  await expect(page.locator("body")).toHaveCSS("font-size", "16px");
});
