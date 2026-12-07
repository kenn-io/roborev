import { expect, test } from "@playwright/test";
import { openReview } from "./support";

test.use({ launchOptions: { ignoreDefaultArgs: ["--hide-scrollbars"] } });

test(
  "does not consume command width",
  { tag: "@local-session" },
  async ({ page }) => {
    await page.setViewportSize({ width: 360, height: 640 });
    const command = `codex exec ${"--option value ".repeat(80)}end`;
    await page.route("**/api/jobs?**", async (route) => {
      const response = await route.fetch();
      const result = await response.json();
      for (const job of result.jobs ?? []) {
        if (job.id === 54) job.command_line = command;
      }
      await route.fulfill({ response, json: result });
    });
    await openReview(page, 54);
    const row = page.getByRole("button", {
      name: `Copy command: ${command}`,
    });
    const gutter = await row.evaluate((element) => {
      let scroller: HTMLElement | null = element;
      while (
        scroller &&
        !(
          getComputedStyle(scroller).overflowY === "auto" &&
          scroller.scrollHeight > scroller.clientHeight
        )
      )
        scroller = scroller.parentElement;
      return scroller ? scroller.offsetWidth - scroller.clientWidth : null;
    });
    expect(gutter).toBe(0);
  },
);
