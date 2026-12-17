import { expect, test } from "@playwright/test";
import { openReview } from "./support";

test("follows live logs at the bottom and keeps earlier lines in view", async ({
  page,
}, testInfo) => {
  await page.addInitScript(() => {
    const nativeFetch = window.fetch.bind(window);
    window.fetch = (input, init) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        window.location.href,
      );
      if (
        url.pathname !== "/api/job/output" ||
        url.searchParams.get("job_id") !== "50" ||
        url.searchParams.get("stream") !== "1"
      ) {
        return nativeFetch(input, init);
      }

      let append: () => void;
      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          const encoder = new TextEncoder();
          let number = 0;
          append = () => {
            number += 1;
            const line = { type: "line", text: `Fixture log line ${number}` };
            controller.enqueue(encoder.encode(`${JSON.stringify(line)}\n`));
          };
          for (let index = 0; index < 120; index++) append();
          window.addEventListener("append-fixture-log", append);
        },
        cancel() {
          window.removeEventListener("append-fixture-log", append);
        },
      });
      return Promise.resolve(
        new Response(body, {
          headers: { "Content-Type": "application/x-ndjson" },
        }),
      );
    };
  });

  await openReview(page, 50);
  await page.getByRole("button", { name: "Log", exact: true }).click();
  const log = page.locator(".log-container");
  const lastLine = log.locator(".log-line").last();
  const follow = page.getByRole("button", { name: "Follow", exact: true });
  const distanceFromBottom = () =>
    log.evaluate(
      (element) =>
        element.scrollHeight - element.clientHeight - element.scrollTop,
    );
  const append = () =>
    page.evaluate(() => window.dispatchEvent(new Event("append-fixture-log")));
  const screenshot = async (name: string) =>
    testInfo.attach(name, {
      body: await page.screenshot(),
      contentType: "image/png",
    });

  await expect(lastLine).toHaveText("Fixture log line 120");
  await expect.poll(distanceFromBottom).toBeLessThanOrEqual(1);
  await log.evaluate((element) => {
    element.scrollTop = element.scrollHeight / 3;
  });
  await expect.poll(distanceFromBottom).toBeGreaterThan(1);
  const readingPosition = await log.evaluate((element) => element.scrollTop);
  await screenshot("reading-earlier-lines");

  await append();
  await expect(lastLine).toHaveText("Fixture log line 121");
  expect(await log.evaluate((element) => element.scrollTop)).toBe(
    readingPosition,
  );
  await expect(follow).toHaveAttribute("aria-pressed", "false");
  await screenshot("new-line-with-position-preserved");

  await follow.click();
  await expect(follow).toHaveAttribute("aria-pressed", "true");
  await append();
  await expect(lastLine).toHaveText("Fixture log line 122");
  await expect.poll(distanceFromBottom).toBeLessThanOrEqual(1);
  await screenshot("following-the-newest-line");
});
