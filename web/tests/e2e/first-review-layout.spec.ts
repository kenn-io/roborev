import { expect, test, type Page } from "@playwright/test";
import { authenticateIfNeeded } from "./support";

// Show the first-run view: no jobs, and a daemon that reports whether a review
// agent is usable.
async function openFirstReview(
  page: Page,
  agentsAvailable: boolean,
): Promise<void> {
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
    json.review_agents_available = agentsAvailable;
    json.automatic_review_agents_available = agentsAvailable;
    await route.fulfill({ response, json });
  });
  await page.goto("/reviews");
  await authenticateIfNeeded(
    page,
    agentsAvailable
      ? page.getByRole("button", { name: "Copy command: roborev review" })
      : page
          .locator('[aria-label="Review agent"]')
          .getByText("No review agent"),
  );
  await page.evaluate(() => document.fonts.ready);
}

function explanationLines(page: Page): Promise<number> {
  return page.locator('[aria-label="Review agent"] .hint').evaluate((node) => {
    const lineHeight = Number.parseFloat(getComputedStyle(node).lineHeight);
    return Math.round(node.getBoundingClientRect().height / lineHeight);
  });
}

for (const width of [1280, 760, 650]) {
  test(`keeps the no-agent explanation on one line at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 800 });
    await openFirstReview(page, false);
    expect(await explanationLines(page)).toBe(1);
  });
}

test("fits the first review command to its text", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.route("**/api/ui/repositories", (route) =>
    route.fulfill({
      json: {
        repositories: [
          {
            name: "project",
            root_path: "/project",
            paused: false,
            post_commit_hook: true,
          },
        ],
      },
    }),
  );
  await openFirstReview(page, true);
  const command = page.locator(".first-review .kit-copy-command");
  const sizes = await command.evaluate((element) => {
    const row = element.querySelector(".kit-copy-command__row")!;
    const text = row.querySelector(".kit-copy-command__text")!;
    const status = row.querySelector(".kit-copy-command__status")!;
    const range = document.createRange();
    range.selectNodeContents(text);
    const box = getComputedStyle(element);
    const rowStyle = getComputedStyle(row);
    const chrome =
      parseFloat(box.borderLeftWidth) +
      parseFloat(box.borderRightWidth) +
      parseFloat(rowStyle.paddingLeft) +
      parseFloat(rowStyle.paddingRight) +
      parseFloat(rowStyle.columnGap) +
      status.getBoundingClientRect().width;
    return {
      box: element.getBoundingClientRect().width,
      text: range.getBoundingClientRect().width,
      chrome,
      commandFont: box.fontSize,
      leadInFont: getComputedStyle(element.previousElementSibling!).fontSize,
    };
  });
  expect(sizes.box).toBeLessThanOrEqual(sizes.text + sizes.chrome + 1);
  expect(sizes.commandFont).toBe(sizes.leadInFont);
});
