import { randomUUID } from "node:crypto";

import { expect, test } from "@playwright/test";

import {
  jobIds,
  jobRow,
  olderJobsMarker,
  openReview,
  openReviews,
  scrollJobsToEnd,
  selectStatus,
} from "./support";

test.describe.serial("native review workspace", () => {
  test("keeps a review comment through navigation and reload", async ({
    page,
  }) => {
    await openReview(page, 51);
    const comment = page.getByPlaceholder("Add a comment...");
    await comment.fill("A review draft");
    await jobRow(page, 52).click();
    await expect(comment).toHaveValue("");
    await comment.fill("Another review draft");
    await jobRow(page, 51).click();
    await expect(comment).toHaveValue("A review draft");
    for (const tab of ["Log", "Prompt"]) {
      await page.getByRole("button", { name: tab, exact: true }).click();
      await page.getByRole("button", { name: "Review", exact: true }).click();
      await expect(comment).toHaveValue("A review draft");
    }
    await page.getByRole("button", { name: "Close review details" }).click();
    await jobRow(page, 51).click();
    await expect(comment).toHaveValue("A review draft");
    await page.reload();
    await expect(comment).toHaveValue("A review draft");
  });

  test("renders application navigation as compact product chrome", async ({
    page,
  }) => {
    await openReviews(page);

    await expect(
      page.getByRole("button", { name: "Reviews", exact: true }),
    ).toHaveAttribute("aria-current", "page");
    await expect(
      page.getByRole("button", { name: "Analytics", exact: true }),
    ).toBeVisible();

    const brandStyle = await page.locator(".brand").evaluate((element) => {
      const style = getComputedStyle(element);
      return {
        fontSize: Number.parseFloat(style.fontSize),
        textDecorationLine: style.textDecorationLine,
      };
    });
    expect(brandStyle.fontSize).toBeLessThanOrEqual(16);
    expect(brandStyle.textDecorationLine).toBe("none");
  });

  test("keeps an opened review inside the application viewport", async ({
    page,
  }) => {
    const viewport = { width: 1280, height: 720 };
    await page.setViewportSize(viewport);
    await openReviews(page);
    await jobRow(page, 52).click();

    const dock = page.getByRole("region", { name: "Review details" });
    await expect(dock).toBeVisible();
    const geometry = await dock.evaluate((element) => {
      const bounds = element.getBoundingClientRect();
      return {
        top: bounds.top,
        bottom: bounds.bottom,
      };
    });
    const table = await page.locator(".table-wrapper").evaluate((element) => ({
      clientHeight: element.clientHeight,
      scrollHeight: element.scrollHeight,
      overflowY: getComputedStyle(element).overflowY,
    }));
    expect(geometry.top).toBeGreaterThanOrEqual(0);
    expect(geometry.bottom).toBeLessThanOrEqual(viewport.height);
    expect(table.scrollHeight).toBeGreaterThan(table.clientHeight);
    expect(table.overflowY).toBe("auto");
  });

  test("loads older pages when the job table scrolls to its end", async ({
    page,
  }) => {
    const pageRequests: string[] = [];
    page.on("request", (request) => {
      const url = new URL(request.url());
      if (
        url.pathname === "/api/jobs" &&
        (url.searchParams.has("cursor") || url.searchParams.has("before"))
      ) {
        pageRequests.push(url.search);
      }
    });
    await openReviews(page);

    await expect(page.locator(".job-row")).toHaveCount(50);
    await expect(page.getByText("project-alpha").first()).toBeVisible();
    await expect(page.getByText("project-beta").first()).toBeVisible();
    expect(pageRequests).toEqual([]);

    await scrollJobsToEnd(page);
    await expect(page.locator(".job-row")).toHaveCount(54);
    await expect(olderJobsMarker(page)).toHaveCount(0);

    await scrollJobsToEnd(page);
    await expect(page.locator(".job-row")).toHaveCount(54);
    expect(pageRequests).toHaveLength(1);
  });

  test("fills a tall job table without scrolling", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 3000 });
    await openReviews(page);

    await expect(page.locator(".job-row")).toHaveCount(54);
    await expect(olderJobsMarker(page)).toHaveCount(0);
  });

  test("loads older pages while the job table is scrolled right", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 360, height: 640 });
    await openReviews(page);
    await expect(page.locator(".job-row")).toHaveCount(50);

    const region = page.getByRole("region", { name: "Review jobs" });
    const scrolledPastWidth = await region.evaluate((element) => {
      element.scrollLeft = element.scrollWidth;
      return element.scrollLeft > element.clientWidth;
    });
    expect(scrolledPastWidth).toBe(true);

    await scrollJobsToEnd(page);
    await expect(page.locator(".job-row")).toHaveCount(54);
  });

  test("keeps the Agent column and a range's branch whole on a phone", async ({
    page,
  }) => {
    await page.route("**/api/jobs?**", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      for (const job of body.jobs) {
        Object.assign(job, { agent: "codex", model: "", branch: "main" });
      }
      await route.fulfill({ response, json: body });
    });
    await page.setViewportSize({ width: 390, height: 844 });
    await openReviews(page);

    const table = await page
      .getByRole("region", { name: "Review jobs" })
      .boundingBox();
    // The text, not the cell: its padding may sit past the edge.
    const agentRight = await page
      .locator(".job-row .col-agent")
      .first()
      .evaluate((el) => {
        const text = document.createRange();
        text.selectNodeContents(el);
        return text.getBoundingClientRect().right;
      });
    expect.soft(agentRight).toBeLessThanOrEqual(table!.x + table!.width);

    const branch = page
      .locator(".job-row", { has: page.locator(".git-ref", { hasText: ".." }) })
      .first()
      .locator(".branch-name");
    expect
      .soft(await branch.evaluate((el) => el.scrollWidth - el.clientWidth))
      .toBeLessThanOrEqual(0);
  });

  test.describe("on a touch phone", () => {
    // A touch device gets larger text, which leaves a range less room.
    test.use({ hasTouch: true, isMobile: true });

    test("keeps a short branch whole beside a commit range", async ({
      page,
    }) => {
      await page.route("**/api/jobs?**", async (route) => {
        const response = await route.fetch();
        const body = await response.json();
        for (const job of body.jobs) {
          // A range review has no commit subject.
          Object.assign(job, {
            repo_name: "widgets",
            branch: "main",
            commit_subject: "",
          });
        }
        await route.fulfill({ response, json: body });
      });
      await page.setViewportSize({ width: 390, height: 844 });
      await openReviews(page);

      const branch = page
        .locator(".job-row", {
          has: page.locator(".git-ref", { hasText: ".." }),
        })
        .first()
        .locator(".branch-name");
      expect(
        await branch.evaluate((el) => el.scrollWidth - el.clientWidth),
      ).toBeLessThanOrEqual(0);
    });
  });

  test("retries an older page that failed to load", async ({ page }) => {
    let failPages = true;
    await page.route("**/api/jobs?**", async (route) => {
      const url = new URL(route.request().url());
      const paging =
        url.searchParams.has("cursor") || url.searchParams.has("before");
      if (paging && failPages) {
        await route.fulfill({
          status: 503,
          contentType: "application/json",
          body: JSON.stringify({ error: "temporarily unavailable" }),
        });
        return;
      }
      await route.continue();
    });
    await openReviews(page);

    await scrollJobsToEnd(page);
    const failure = page.getByRole("alert").filter({
      hasText: "Could not load more jobs.",
    });
    await expect(failure).toBeVisible();
    await expect(page.locator(".job-row")).toHaveCount(50);

    failPages = false;
    await failure.getByRole("button", { name: "Retry" }).click();
    await expect(page.locator(".job-row")).toHaveCount(54);
    await expect(failure).toHaveCount(0);
  });

  test("renders closed state for seeded review rows", async ({ page }) => {
    await openReviews(page);
    await scrollJobsToEnd(page);
    await expect(olderJobsMarker(page)).toHaveCount(0);

    await expect(jobRow(page, 42).locator(".col-closed")).toHaveText("yes");
    await expect(jobRow(page, 51).locator(".col-closed")).toHaveText("no");
    await expect(jobRow(page, 50).locator(".col-closed")).toHaveText("--");
  });

  test("opens a review without downloading the full job history", async ({
    page,
  }) => {
    const unboundedJobRequests: string[] = [];
    page.on("request", (request) => {
      const url = new URL(request.url());
      if (
        url.pathname === "/api/jobs" &&
        url.searchParams.get("limit") === "0"
      ) {
        unboundedJobRequests.push(url.pathname);
      }
    });

    await openReviews(page);
    await jobRow(page, 52).click();

    await expect(
      page.getByRole("region", { name: "Review details" }),
    ).toBeVisible();
    await expect(page.locator(".review-dock-header .job-id")).toContainText(
      "52",
    );
    expect(unboundedJobRequests).toEqual([]);
  });

  test("filters and sorts the live listing", async ({ page }) => {
    await openReviews(page);
    await selectStatus(page, "Failed");

    await expect(
      page.locator(".status-badge.status-failed").first(),
    ).toBeVisible();
    await expect(page.locator(".status-badge:not(.status-failed)")).toHaveCount(
      0,
    );
    await expect(page.locator(".count-queued")).toContainText("0 queued");
    await expect(page.locator(".count-running")).toContainText("0 running");
    await expect(page.locator(".count-done")).toContainText("0 done");

    await selectStatus(page, "All statuses");
    const idHeader = page.getByRole("columnheader", { name: "ID" });
    await idHeader.getByRole("button").click();
    await expect(idHeader).toHaveAttribute("aria-sort", "descending");
    await idHeader.getByRole("button").click();
    await expect(idHeader).toHaveAttribute("aria-sort", "ascending");
    await expect(jobIds(page)).toHaveText(
      Array.from({ length: 50 }, (_, index) => String(index + 1)),
    );

    const pageRequest = page.waitForRequest((request) => {
      const url = new URL(request.url());
      return url.pathname === "/api/jobs" && url.searchParams.has("cursor");
    });
    await scrollJobsToEnd(page);
    const pageQuery = new URL((await pageRequest).url()).searchParams;
    expect(pageQuery.get("sort")).toBe("id");
    expect(pageQuery.get("direction")).toBe("asc");
    await expect(olderJobsMarker(page)).toHaveCount(0);
    // Jobs 54 and 55 are panel members and list under their panel row.
    await expect(jobIds(page)).toHaveText([
      ...Array.from({ length: 53 }, (_, index) => String(index + 1)),
      "56",
    ]);

    const closedHeader = page.getByRole("columnheader", {
      name: "Closed",
      exact: true,
    });
    await closedHeader.getByRole("button").click();
    await expect(closedHeader).toHaveAttribute("aria-sort", "ascending");
    await expect(idHeader).not.toHaveAttribute("aria-sort");
  });

  test("shows the start of a new sort order after scrolling down", async ({
    page,
  }) => {
    await openReviews(page);
    await scrollJobsToEnd(page);
    await expect(page.locator(".job-row")).toHaveCount(54);
    await scrollJobsToEnd(page);

    const pageRequests: string[] = [];
    page.on("request", (request) => {
      const url = new URL(request.url());
      if (url.pathname === "/api/jobs" && url.searchParams.has("cursor")) {
        pageRequests.push(url.search);
      }
    });
    const idHeader = page.getByRole("columnheader", { name: "ID" });
    await idHeader.getByRole("button").click();

    await expect(idHeader).toHaveAttribute("aria-sort", "descending");
    await expect(jobIds(page).first()).toHaveText("56");
    await expect(jobRow(page, 56)).toBeInViewport();
    await expect(page.locator(".job-row")).toHaveCount(50);
    // Intersection observers report during rendering, so two frames give a
    // sentinel left in view the chance to request another page.
    await page.evaluate(
      () =>
        new Promise((resolve) =>
          requestAnimationFrame(() => requestAnimationFrame(resolve)),
        ),
    );
    await expect(page.locator(".job-row")).toHaveCount(50);
    expect(pageRequests).toEqual([]);
  });

  test("filters by project, ref, and closed state", async ({ page }) => {
    await openReviews(page);

    await page.locator(".picker-button").click();
    await page.keyboard.type("beta");
    await expect(
      page.getByRole("searchbox", { name: "Filter repos" }),
    ).toHaveValue("beta");
    await page.locator(".repo-item", { hasText: "project-beta" }).click();
    await expect(page.locator(".job-row").first()).toBeVisible();
    await expect(
      page.locator(".repo-name", { hasText: "project-alpha" }),
    ).toHaveCount(0);

    await page.locator(".picker-button").click();
    await page.locator(".dropdown-item", { hasText: /^All Repos$/ }).click();
    const search = page.getByRole("searchbox", { name: "Search by ref" });
    await search.fill("0000000000000000000000000000000000000034");
    await expect(page.locator(".job-row")).toHaveCount(1);
    await expect(jobRow(page, 52)).toBeVisible();
    await expect(jobRow(page, 52).locator(".col-closed")).toHaveText("no");

    await search.fill("");
    await expect(jobRow(page, 42)).toBeVisible();
    await page.getByRole("checkbox", { name: "Hide closed" }).check();
    await expect(jobRow(page, 42)).toHaveCount(0);
  });

  test("restores review preferences after a reload", async ({ page }) => {
    await openReviews(page);
    const hideClosed = page.getByRole("checkbox", { name: "Hide closed" });
    await hideClosed.check();
    await expect(jobRow(page, 42)).toHaveCount(0);

    await page.reload();
    await expect(hideClosed).toBeChecked();
    await expect(jobRow(page, 42)).toHaveCount(0);
  });

  test("shows an empty result without losing the filter controls", async ({
    page,
  }) => {
    await openReviews(page);
    await page
      .getByRole("searchbox", { name: "Search by ref" })
      .fill("no-such-fixture-ref");

    await expect(
      page.getByText("No reviews match", { exact: true }),
    ).toBeVisible();
    await expect(
      page.getByRole("searchbox", { name: "Search by ref" }),
    ).toBeVisible();
    await expect(page.locator(".count-queued")).toContainText("0 queued");
    await expect(page.locator(".count-running")).toContainText("0 running");
    await expect(page.locator(".count-done")).toContainText("0 done");
    await expect(page.locator(".count-failed")).toContainText("0 failed");

    await page.getByRole("button", { name: "Clear filters" }).click();
    await expect(
      page.getByRole("searchbox", { name: "Search by ref" }),
    ).toHaveValue("");
    await expect(page.locator(".job-row").first()).toBeVisible();
  });

  test("opens a deep-linked rich review with comments", async ({ page }) => {
    await openReview(page, 52);

    await expect(page.locator(".review-dock-header .job-id")).toContainText(
      "52",
    );
    await expect(
      page.getByRole("heading", { name: "Streaming errors are discarded" }),
    ).toBeVisible();
    await expect(page.locator(".review-content pre.shiki")).toBeVisible();
    await expect(
      page.locator(".review-content .kit-mermaid-viewer__pan svg.flowchart"),
    ).toBeVisible();
    await expect(page.locator(".response-item")).toHaveCount(2);
  });

  test("shows why a failed review produced no output", async ({ page }) => {
    await openReview(page, 48);

    await expect(page.getByRole("alert")).toContainText("Review failed");
    await expect(page.getByRole("alert")).toContainText(
      "fixture agent exited before producing a review",
    );
  });

  test("renders compact output, persisted logs, and the review prompt", async ({
    page,
  }) => {
    await openReview(page, 53);
    await expect(
      page.getByText("No issues found after consolidated review."),
    ).toBeVisible();
    await expect(
      page.locator(".col-review-type", { hasText: "compact" }),
    ).toBeVisible();

    await openReview(page, 52);
    await page.getByRole("button", { name: "Log", exact: true }).click();
    await expect(page.getByText("fixture review started")).toBeVisible();
    await expect(page.getByText("streamed analysis complete")).toBeVisible();
    await page.getByRole("button", { name: "Prompt", exact: true }).click();
    await expect(page.locator(".prompt-text")).toHaveText(
      "Review the fixture change",
    );
  });

  test("preserves deep links through reload and browser history", async ({
    page,
  }) => {
    await openReviews(page);
    await jobRow(page, 52).click();
    await expect(page).toHaveURL(/\/reviews\/52$/);

    await page.reload();
    await expect(page.locator(".review-dock-header .job-id")).toContainText(
      "52",
    );
    await page.goBack();
    await expect(page).toHaveURL(/\/reviews$/);
    await expect(
      page.getByRole("region", { name: "Review details" }),
    ).not.toBeVisible();
    await page.goForward();
    await expect(page).toHaveURL(/\/reviews\/52$/);
    await expect(
      page.getByRole("region", { name: "Review details" }),
    ).toBeVisible();
  });

  test("authenticates the fetch-based event stream", async ({ page }) => {
    const streamRequest = page.waitForRequest((request) =>
      request.url().includes("/api/stream/events"),
    );
    await openReviews(page);

    const request = await streamRequest;
    expect(request.headers()["x-roborev-web-session"]).toBeTruthy();
  });

  test("reconnects the event stream after a transport failure", async ({
    page,
  }) => {
    let attempts = 0;
    await page.route("**/api/stream/events", async (route) => {
      attempts += 1;
      if (attempts === 1) {
        await route.abort("connectionfailed");
        return;
      }
      await route.continue();
    });

    await openReviews(page);
    await expect.poll(() => attempts).toBeGreaterThanOrEqual(2);
  });

  test("recovers the workspace when daemon health returns", async ({
    page,
  }) => {
    await openReviews(page);
    let unavailable = true;
    await page.route("**/api/status", async (route) => {
      if (unavailable) {
        await route.fulfill({
          status: 503,
          contentType: "application/json",
          body: JSON.stringify({ error: "temporarily unavailable" }),
        });
        return;
      }
      await route.continue();
    });

    await page.reload();
    await expect(
      page.getByText("Can't reach Roborev", { exact: true }),
    ).toBeVisible();
    await expect(
      page.getByText("Error code: 503", { exact: true }),
    ).toBeVisible();
    unavailable = false;
    await page.getByRole("button", { name: "Try again" }).click();
    await expect(
      page.getByRole("region", { name: "Review jobs" }),
    ).toBeVisible();
    await expect(page.locator(".job-row").first()).toBeVisible();
  });

  test("keeps the prior listing visible when a filtered refresh fails", async ({
    page,
  }) => {
    await openReviews(page);
    await expect(jobRow(page, 52)).toBeVisible();
    await page.route("**/api/jobs?**", (route) =>
      route.fulfill({
        status: 503,
        contentType: "application/json",
        body: JSON.stringify({ error: "temporarily unavailable" }),
      }),
    );

    await selectStatus(page, "Failed");
    await expect(
      page.getByText("Error code: 503", { exact: true }),
    ).toBeVisible();
    await expect(jobRow(page, 52)).toBeVisible();

    await page.unroute("**/api/jobs?**");
    await selectStatus(page, "All statuses");
    await expect(page.getByText("Error code: 503")).toHaveCount(0);
    await expect(jobRow(page, 52)).toBeVisible();
  });

  test("retries a failed fetch-based job output stream", async ({ page }) => {
    let attempts = 0;
    await page.route("**/api/job/output?**", async (route) => {
      attempts += 1;
      if (attempts === 1) {
        await route.abort("connectionfailed");
        return;
      }
      await route.continue();
    });

    await openReview(page, 50);
    await page.getByRole("button", { name: "Log", exact: true }).click();
    await expect.poll(() => attempts).toBeGreaterThanOrEqual(2);
  });

  test("keeps the review table horizontally reachable in a narrow viewport", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 640, height: 720 });
    await openReviews(page);

    const overflow = await page
      .locator(".table-wrapper")
      .evaluate((element) => ({
        clientWidth: element.clientWidth,
        scrollWidth: element.scrollWidth,
        overflowX: getComputedStyle(element).overflowX,
      }));
    expect(overflow.scrollWidth).toBeGreaterThan(overflow.clientWidth);
    expect(overflow.overflowX).toBe("auto");
    await page.locator(".table-wrapper").evaluate((element) => {
      element.scrollLeft = element.scrollWidth;
    });
    await expect(
      page.getByRole("columnheader", { name: "Closed", exact: true }),
    ).toBeVisible();
    await expect(jobRow(page, 50).locator(".col-closed")).toHaveText("--");
  });

  test("posts a comment through the daemon mutation contract", async ({
    page,
  }) => {
    // Leave the seeded comments on job 52 intact when the group is replayed.
    await openReview(page, 51);
    const comment = `Browser parity comment ${randomUUID()}`;

    await page.locator(".comment-textarea").fill(comment);
    await page.locator(".submit-btn").click();

    await expect(
      page.locator(".response-item", { hasText: comment }),
    ).toHaveCount(1);
    const response = await page.evaluate(async () => {
      const session = sessionStorage.getItem("roborev.web.session");
      const result = await fetch("/api/comments?job_id=51", {
        headers: { "X-Roborev-Web-Session": session ?? "" },
      });
      return { status: result.status, body: await result.text() };
    });
    expect(response.status).toBe(200);
    expect(response.body).toContain(comment);

    await openReview(page, 52);
    await expect(page.locator(".response-item")).toHaveCount(2);
  });

  test("closes a review and reflects the authoritative result", async ({
    page,
  }) => {
    await openReview(page, 51);
    const actions = page.getByRole("group", { name: "Review actions" });

    await actions.getByRole("button", { name: "Close Review" }).click();
    await expect(actions.getByRole("button", { name: "Reopen" })).toBeVisible();
    await expect(jobRow(page, 51).locator(".col-closed")).toHaveText("yes");
    await actions.getByRole("button", { name: "Reopen" }).click();
    await expect(
      actions.getByRole("button", { name: "Close Review" }),
    ).toBeVisible();
    await expect(jobRow(page, 51).locator(".col-closed")).toHaveText("no");
  });

  test("shows only actions supported by a token session", async ({ page }) => {
    await openReview(page, 50);
    const queuedActions = page.getByRole("group", { name: "Review actions" });
    await queuedActions.getByRole("button", { name: "Cancel" }).click();
    await expect(
      page.locator(".review-dock-header .status-badge"),
    ).toContainText("canceled");

    await openReview(page, 48);
    const failedActions = page.getByRole("group", { name: "Review actions" });
    await expect(
      failedActions.getByRole("button", { name: "Rerun" }),
    ).toHaveCount(0);
  });

  test(
    "reruns jobs through a local session",
    { tag: "@local-session" },
    async ({ page }) => {
      await openReview(page, 48);
      const actions = page.getByRole("group", { name: "Review actions" });
      await actions.getByRole("button", { name: "Rerun" }).click();
      await expect(
        page.locator(".review-dock-header .status-badge"),
      ).toContainText("queued");
    },
  );

  test("expands panel members and shows reasoning without commands in a token session", async ({
    page,
  }) => {
    await openReviews(page);
    const parent = jobRow(page, 56);
    await expect(parent).toBeVisible();

    await parent.getByRole("button", { name: "Expand panel" }).click();

    await expect(page.locator(".job-row.member")).toHaveCount(2);
    await expect(
      page.locator(".member-name", { hasText: "correctness" }),
    ).toBeVisible();
    await expect(
      page.locator(".member-name", { hasText: "security" }),
    ).toBeVisible();
    await expect(jobRow(page, 54).locator(".col-closed")).toHaveText("--");

    await jobRow(page, 54).click();
    const drawer = page.getByRole("region", { name: "Review details" });
    await expect(drawer.getByText("Reasoning: thorough")).toBeVisible();
    await drawer.getByRole("button", { name: "Prompt", exact: true }).click();
    await expect(drawer.locator(".prompt-frame")).toBeVisible();
    const anyCommand = drawer.getByRole("button", { name: /^Copy command/ });
    await expect(anyCommand).toHaveCount(0);

    await jobRow(page, 55).click();
    await expect(anyCommand).toHaveCount(0);
    await expect(drawer.getByText("Reasoning: thorough")).toHaveCount(0);
  });

  test(
    "shows and copies recorded commands in a local session",
    { tag: "@local-session" },
    async ({ page, context }) => {
      await context.grantPermissions(["clipboard-read", "clipboard-write"]);
      await openReview(page, 54);
      const drawer = page.getByRole("region", { name: "Review details" });
      const command =
        "codex exec --model fixture-large -c model_reasoning_effort=high";
      await expect(drawer.getByText("Reasoning: thorough")).toBeVisible();
      const commandBox = drawer.getByRole("button", {
        name: `Copy command: ${command}`,
      });
      await drawer.getByRole("button", { name: "Prompt", exact: true }).click();
      await commandBox.click();
      await expect
        .poll(() => page.evaluate(() => navigator.clipboard.readText()))
        .toBe(command);
      await openReview(page, 55);
      await drawer.getByRole("button", { name: "Prompt", exact: true }).click();
      await expect(
        drawer.getByRole("button", { name: /^Copy command/ }),
      ).toHaveCount(0);
      await expect(drawer.getByText("Reasoning: thorough")).toHaveCount(0);
    },
  );

  test("preserves transplanted keyboard navigation and help", async ({
    page,
  }) => {
    let releaseRequests = 0;
    await page.route("**/api/releases", async (route) => {
      releaseRequests += 1;
      await route.fulfill({
        json: {
          releases: [],
          fetched_at: "2026-09-01T12:00:00Z",
          stale: false,
        },
      });
    });
    await openReviews(page);

    await page.keyboard.press("?");
    await expect(
      page.getByText("Keyboard shortcuts", { exact: true }),
    ).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(
      page.getByText("Keyboard shortcuts", { exact: true }),
    ).toHaveCount(0);

    // The sheet's search box takes focus and accepts ? as a key to look up.
    await page.keyboard.press("?");
    const shortcutSearch = page.getByRole("searchbox", {
      name: "Search shortcuts",
    });
    await expect(shortcutSearch).toBeFocused();
    await page.keyboard.press("?");
    await expect(shortcutSearch).toHaveValue("?");
    // Escape empties the box, then closes the sheet.
    await page.keyboard.press("Escape");
    await page.keyboard.press("Escape");
    await expect(
      page.getByText("Keyboard shortcuts", { exact: true }),
    ).toHaveCount(0);

    await page.keyboard.press("j");
    const highlighted = page.locator(".job-row.highlighted");
    await expect(highlighted).toHaveCount(1);
    const id = (
      await highlighted.locator(".col-id .job-id").textContent()
    )?.trim();

    await page.getByRole("button", { name: "Release notes" }).click();
    await expect(
      page.getByText("Roborev release notes", { exact: true }),
    ).toBeVisible();
    await expect(page.getByText("No published releases found.")).toBeVisible();
    expect(releaseRequests).toBe(1);
    await page.keyboard.press("j");
    await expect(highlighted.locator(".col-id .job-id")).toHaveText(id ?? "");
    await page.keyboard.press("Escape");

    await page.getByRole("button", { name: "Release notes" }).click();
    await expect(page.getByText("No published releases found.")).toBeVisible();
    expect(releaseRequests).toBe(2);
    await page.keyboard.press("Escape");

    // Closing the dialog returns focus to its button; move it off so Enter opens the job.
    await page.evaluate(() => (document.activeElement as HTMLElement).blur());
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(new RegExp(`/reviews/${id}$`));
    await page.keyboard.press("Escape");
    await expect(page).toHaveURL(/\/reviews$/);
  });

  test("Escape closes the repository picker before the review drawer", async ({
    page,
  }) => {
    await openReview(page, 51);
    const drawer = page.getByRole("region", { name: "Review details" });
    const picker = page.getByTitle("Filter by repository");
    const search = page.getByRole("searchbox", { name: "Filter repos" });

    await picker.click();
    await expect(search).toBeFocused();
    await search.fill("repo");
    await page.keyboard.press("Escape");
    await expect(search).toHaveValue("");
    await expect(drawer).toBeVisible();

    // Move off the search box: the page's own shortcuts ignore keys typed there.
    await page.keyboard.press("Tab");
    await expect(search).not.toBeFocused();
    await page.keyboard.press("Escape");
    await expect(search).toHaveCount(0);
    await expect(drawer).toBeVisible();
    await expect(picker).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(drawer).toHaveCount(0);
  });

  test("Escape closes the filter dropdown before the review drawer", async ({
    page,
  }) => {
    await openReview(page, 51);
    const drawer = page.getByRole("region", { name: "Review details" });
    const panel = page.locator(".kit-filter-dropdown__panel");

    await page
      .locator(".kit-filter-dropdown__btn", { hasText: "Filter" })
      .click();
    await expect(panel).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(panel).toHaveCount(0);
    await expect(drawer).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(drawer).toHaveCount(0);
  });
});
