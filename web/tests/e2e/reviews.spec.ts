import { randomUUID } from "node:crypto";

import { expect, test, type Page } from "@playwright/test";

import type { ReviewJob } from "../../src/lib/api/generated/models";
import {
  jobsPage,
  makeJob,
  makeMember,
  makePanelParent,
} from "../../src/lib/testing/review-jobs";
import {
  jobIds,
  jobRow,
  olderJobsMarker,
  openReview,
  openReviews,
  scrollJobsToEnd,
  selectStatus,
} from "./support";

async function holdUpdate(page: Page, id: number) {
  const stream = Promise.withResolvers<void>();
  // Hold reconnects until teardown so only this event triggers a refresh.
  await page.route("**/api/stream/events", () => {});
  await page.route(
    "**/api/stream/events",
    async (route) => {
      await stream.promise;
      await route.fulfill({
        contentType: "application/x-ndjson",
        body:
          JSON.stringify({
            type: "review.updated",
            job_id: id,
            ts: "2026-08-04T13:00:00Z",
            repo: "new",
            repo_name: "new",
            sha: "abc",
          }) + "\n",
      });
    },
    { times: 1 },
  );
  return stream;
}

test.describe("Reviews grid refresh", () => {
  test("keeps the hovered job through panel refresh, failure and retry", async ({
    page,
  }) => {
    const stream = await holdUpdate(page, 56);
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    await page.getByRole("button", { name: "Expand panel" }).click();
    await expect(page.locator('[data-job-id="54"]')).toBeVisible();

    const failure = Promise.withResolvers<void>();
    const recovery = Promise.withResolvers<void>();
    let retrying = false;
    await page.route("**/api/jobs?**", async (route) => {
      if (!new URL(route.request().url()).searchParams.has("panel_run"))
        return route.continue();
      if (!retrying) {
        await failure.promise;
        return route.fulfill({ status: 503 });
      }
      await recovery.promise;
      return route.continue();
    });

    const tile = page.locator('[data-job-id="52"]');
    await tile.hover();
    const before = await tile.boundingBox();
    const checkTarget = async () => {
      await expect(page.getByRole("tooltip")).toContainText(
        "Fixture change 52",
      );
      expect(await tile.boundingBox()).toEqual(before);
    };
    await checkTarget();
    stream.resolve();
    const refreshing = page.getByText("Refreshing reviewers");
    await expect(refreshing).toBeVisible();
    await checkTarget();
    await expect(refreshing).toContainText("Job 56");
    failure.resolve();
    const error = page.getByRole("alert").filter({ hasText: "Job 56" });
    await expect(error).toContainText("Could not refresh reviewers");
    await checkTarget();
    retrying = true;
    await error.getByRole("button", { name: "Retry" }).press("Enter");
    await expect(refreshing).toBeVisible();
    await checkTarget();
    recovery.resolve();
    await expect(refreshing).toBeHidden();
    await expect(error).toBeHidden();
    await checkTarget();
    await page.mouse.down();
    await page.mouse.up();
    await expect(page).toHaveURL(/\/reviews\/52$/);
  });

  test("the panel retry stays clickable below a tall grid", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 660 });
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    let fail = true;
    await page.route("**/api/jobs?**", (route) => {
      if (fail && new URL(route.request().url()).searchParams.has("panel_run"))
        return route.fulfill({ status: 503 });
      return route.continue();
    });
    await page.getByRole("button", { name: "Expand panel" }).click();
    const retry = page.getByRole("button", { name: "Retry", exact: true });
    await expect(retry).toBeVisible();
    await expect(retry).not.toBeInViewport();
    fail = false;
    await retry.click();
    await expect(page.locator('[data-job-id="54"]')).toBeVisible();
    await expect(retry).toBeHidden();
  });

  for (const action of ["click", "Enter"]) {
    test(
      action + " preserves its target across status and heading changes",
      async ({ page }) => {
        await page.setViewportSize({ width: 900, height: 820 });
        const stream = await holdUpdate(page, 48);
        let updated = false;
        await page.route("**/api/jobs?**", async (route) => {
          const params = new URL(route.request().url()).searchParams;
          if (params.get("sort") !== "status") return route.continue();
          const ids = updated ? [47, 48, 49, 50] : [47, 49, 48];
          const rows = ids.map((id): ReviewJob => {
            const repo = id === 47 ? 1 : id === 50 ? 3 : 2;
            return {
              ...makeJob(id),
              repo_id: repo,
              repo_name: repo === 2 ? "worker" : "api",
              repo_path: "/example/projects/libraries/project-" + repo + "/api",
              status: id === 48 && !updated ? "running" : "done",
              commit_subject: updated ? "Updated" : "Original",
            };
          });
          await route.fulfill({ json: jobsPage(rows, {}) });
        });
        await openReviews(page);
        await page
          .getByRole("columnheader", { name: "Status" })
          .getByRole("button")
          .click();
        await expect(jobRow(page, 48)).toContainText("running");
        await page.getByRole("radio", { name: "Grid" }).click();
        const focused = page.locator('[data-job-id="48"]');
        const hovered = page.locator('[data-job-id="49"]');
        await focused.focus();
        await hovered.hover();
        await expect(page.getByRole("tooltip")).toContainText("Original");
        updated = true;
        stream.resolve();
        await expect(page.locator('[data-repo-id="1"] h3')).toContainText(
          "libraries",
        );
        if (action === "click") {
          await expect(page.getByRole("tooltip")).toContainText("Updated");
          await page.mouse.down();
          await page.mouse.up();
          await expect(page).toHaveURL(/\/reviews\/49$/);
        } else {
          await expect(focused).toBeFocused();
          await expect(focused).toContainText("done");
          await page.keyboard.press("Enter");
          await expect(page).toHaveURL(/\/reviews\/48$/);
          await page.keyboard.press("Escape");
          await expect(focused).toBeFocused();
        }
      },
    );
  }

  test("keyboard expansion reveals members while another repository is hovered", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1780, height: 1200 });
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    await page.locator('[data-job-id="56"]').focus();
    await page.locator('[data-job-id="44"]').hover();
    await expect(page.getByRole("tooltip")).toContainText("Fixture change 44");
    await page.keyboard.press("ArrowRight");
    await expect(
      page.getByRole("button", { name: "Collapse panel" }),
    ).toBeVisible();
    await expect(page.locator('[data-job-id="54"]')).toBeVisible();
  });

  for (const drawer of ["open", "closed"]) {
    test(`keeps the pointer target after activation with the drawer ${drawer}`, async ({
      page,
    }) => {
      const stream = await holdUpdate(page, 53);
      let updated = false;
      await page.route("**/api/jobs?**", async (route) => {
        if (new URL(route.request().url()).searchParams.has("id"))
          return route.continue();
        const rows = [makeJob(52), makeJob(51)];
        if (updated) {
          rows[0]!.status = "running";
          rows.unshift(makeJob(53));
        }
        await route.fulfill({ json: jobsPage(rows, {}) });
      });
      await openReviews(page);
      await page.getByRole("radio", { name: "Grid" }).click();
      const tile = page.locator('[data-job-id="51"]');
      await tile.click();
      await expect(page).toHaveURL(/\/reviews\/51$/);
      if (drawer === "closed") {
        await page.keyboard.press("Escape");
        await expect(tile).toBeFocused();
      }
      const before = await tile.boundingBox();
      updated = true;
      stream.resolve();
      await expect(page.locator('[data-job-id="52"]')).toContainText("running");
      expect(await tile.boundingBox()).toEqual(before);
      await page.mouse.down();
      await page.mouse.up();
      await expect(page.locator(".tile").first()).toHaveAttribute(
        "data-job-id",
        "53",
      );
      await expect(page).toHaveURL(/\/reviews\/51$/);
    });
  }

  for (const panel of [
    "earlier",
    "later",
    "before the target",
    "above on mobile",
  ]) {
    test(`keeps the hovered job after toggling a panel ${panel} in the grid`, async ({
      page,
    }) => {
      const mobile = panel === "above on mobile";
      const delayed = mobile || panel === "before the target";
      const members = Promise.withResolvers<void>();
      if (!delayed) members.resolve();
      await page.setViewportSize({ width: mobile ? 320 : 1780, height: 1200 });
      const stream = await holdUpdate(page, 53);
      let updated = false;
      await page.route("**/api/jobs?**", async (route) => {
        const params = new URL(route.request().url()).searchParams;
        if (params.has("id")) return route.continue();
        const parent = makePanelParent(56);
        const row = (updated ? [53, 52] : [52]).map((id) => ({
          ...makeJob(id),
          repo_id: panel === "earlier" || mobile ? 2 : 1,
          commit_subject: updated ? "Updated" : "Original",
        }));
        // Force the reviewers to wrap in the preceding repository.
        if (mobile)
          row.unshift({ ...makeJob(50), repo_id: 1, commit_subject: "Extra" });
        if (params.has("panel_run")) await members.promise;
        const jobs = params.has("panel_run")
          ? [makeMember(54, "run-56", 0), makeMember(55, "run-56", 1)]
          : panel === "later"
            ? [...row, parent]
            : [parent, ...row];
        await route.fulfill({ json: jobsPage(jobs, {}) });
      });
      await openReviews(page);
      await page.getByRole("radio", { name: "Grid" }).click();
      const expand = page.getByRole("button", { name: "Expand panel" });
      if (delayed) await expand.click();
      else await expand.focus();
      const tile = page.locator('[data-job-id="52"]');
      await tile.hover();
      const before = await tile.boundingBox();
      const preview = page.getByRole("tooltip");
      await expect(preview).toContainText("Original");
      const member = page.locator('[data-job-id="54"]');
      if (!delayed) {
        await page.keyboard.press("ArrowRight");
        await expect(member).toBeVisible();
      } else {
        await expect(page.getByText(/Loading reviewers/)).toBeVisible();
      }
      updated = true;
      stream.resolve();
      await expect(preview).toContainText("Updated");
      members.resolve();
      await expect(member).toBeVisible();
      expect(await tile.boundingBox()).toEqual(before);
      await page.keyboard.press("ArrowLeft");
      await expect(member).toBeHidden();
      expect(await tile.boundingBox()).toEqual(before);
      await page.keyboard.press("ArrowRight");
      await expect(member).toBeVisible();
      await expect(preview).toContainText("deadbeef52");
      await page.mouse.down();
      await page.mouse.up();
      await expect(page).toHaveURL(/\/reviews\/52$/);
    });
  }

  test("waits for visible progress before paging again under hover", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1550, height: 950 });
    const ready = Promise.withResolvers<void>();
    const rows = Array.from({ length: 101 }, (_, i) => ({
      ...makeJob(150 - i),
      repo_id: i === 1 ? 2 : 1,
    }));
    const pages: string[] = [];
    await page.route("**/api/jobs?**", async (route) => {
      const params = new URL(route.request().url()).searchParams;
      const cursor = params.get("cursor") ?? undefined;
      if (cursor) {
        pages.push(cursor);
        await ready.promise;
      }
      await route.fulfill({
        json: jobsPage(rows, { cursor, limit: Number(params.get("limit")) }),
      });
    });
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    await page.locator('[data-job-id="149"]').hover();
    await expect(page.getByRole("tooltip")).toContainText("deadbeef149");
    ready.resolve();
    await expect(
      page.getByRole("button", { name: "Load more jobs" }),
    ).toBeVisible();
    expect(pages).toEqual(["50"]);
    await page.mouse.move(0, 0);
    await expect(page.locator(".tile")).toHaveCount(rows.length);
    expect(pages).toEqual(["50", "100"]);
  });
});

test.describe("Reviews grid", () => {
  test("j and k in the Table drawer move only the highlight", async ({
    page,
  }) => {
    await openReviews(page);
    await jobRow(page, 52).click();
    const review = page.getByRole("button", { name: "Review", exact: true });
    await review.focus();
    for (const [key, id] of [
      ["j", 51],
      ["k", 52],
      ["k", 53],
    ] as const) {
      await page.keyboard.press(key);
      await expect(jobRow(page, id)).toHaveClass(/highlighted/);
      await expect(review).toBeFocused();
      await expect(page).toHaveURL(/\/reviews\/52$/);
    }
    await page.keyboard.press("Escape");
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/reviews\/53$/);
  });

  test("table navigation starts at the row reached by Tab", async ({
    page,
  }) => {
    await openReviews(page);
    await jobRow(page, 52).click();
    await page.keyboard.press("Tab");
    await page.keyboard.press("Tab");
    await expect(jobRow(page, 50)).toBeFocused();
    await expect(page).toHaveURL(/\/reviews\/52$/);
    await page.keyboard.press("j");
    await expect(jobRow(page, 49)).toBeFocused();
    await expect(jobRow(page, 52)).toHaveClass(/selected/);
    await expect(page).toHaveURL(/\/reviews\/52$/);
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/reviews\/49$/);
  });

  for (const from of ["comment", "scrolled list"]) {
    test(`Escape reveals the grid opener from the ${from}`, async ({
      page,
    }) => {
      await page.setViewportSize({ width: 390, height: 844 });
      await openReviews(page);
      await page.getByRole("radio", { name: "Grid" }).click();
      const tile = page.getByRole("button", { name: "52 done", exact: true });
      await tile.press("Enter");
      const comment = page.getByPlaceholder("Add a comment...");
      await expect(comment).toBeVisible();
      if (from === "comment") {
        await page.keyboard.press("c");
        await expect(comment).toBeFocused();
        await page.keyboard.type("jk");
        await expect(comment).toHaveValue("jk");
      } else {
        await scrollJobsToEnd(page);
        await expect(tile).not.toBeInViewport();
      }
      await page.keyboard.press("Escape");
      await expect(page).toHaveURL(/\/reviews$/);
      await expect(tile).toBeFocused();
      await expect(tile).toBeInViewport();
    });
  }

  test("j and Enter open the highlighted table row after switching back", async ({
    page,
  }) => {
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    await page.getByRole("radio", { name: "Table" }).click();
    await page.keyboard.press("j");
    await expect(jobRow(page, 56)).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/reviews\/56$/);
  });

  test("j and k leave drawer shortcuts on the selected review", async ({
    page,
  }) => {
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    await page.getByRole("button", { name: "52 done", exact: true }).click();
    const review = page.getByRole("button", { name: "Review", exact: true });
    for (const key of ["j", "k"]) {
      await page.keyboard.press(key);
      await expect(review).toBeFocused();
      await expect(page).toHaveURL(/\/reviews\/52$/);
    }
    // Returning to the list restores navigation and keeps the open drawer
    // on the same job as the focused tile.
    await page.getByRole("button", { name: "52 done", exact: true }).press("j");
    await expect(
      page.getByRole("button", { name: "51 done", exact: true }),
    ).toBeFocused();
    await expect(page).toHaveURL(/\/reviews\/51$/);
  });

  test("previews job status and verdict, navigates in row order and returns focus", async ({
    page,
  }) => {
    await openReviews(page);
    const table = page.getByRole("radio", { name: "Table" });
    await expect(table).toBeChecked();
    const requests: string[] = [];
    page.on("request", (request) => {
      const { pathname, searchParams } = new URL(request.url());
      if (
        pathname.endsWith("/api/review") ||
        (pathname.endsWith("/api/jobs") && searchParams.has("id"))
      )
        requests.push(request.url());
    });
    await table.press("ArrowRight");
    const tile = page.getByRole("button", { name: /^52 done$/ });
    const parent = page.getByRole("button", { name: /^56 done$/ });
    const preview = page.getByRole("tooltip");
    await page.getByRole("button", { name: /^48 failed$/ }).hover();
    await expect(preview).toContainText("Fixture change 48");
    await expect(preview).not.toContainText("Fail");
    await page.mouse.move(0, 0);
    await expect(preview).toHaveCount(0);

    await parent.focus();
    await expect(preview).toContainText("Verdict Fail");
    await expect(preview).toContainText("1 failed");
    await page.keyboard.press("j");
    await expect(tile).toBeFocused();
    await expect(preview).toContainText("Fixture change 52");
    await expect(preview).toContainText(
      "0000000000000000000000000000000000000034",
    );
    await expect(preview).toContainText("Fail");
    await page.keyboard.press("Escape");
    await expect(preview).toHaveCount(0);
    await expect(page).toHaveURL(/\/reviews$/);
    const expand = page.getByRole("button", { name: "Expand panel" });
    await expand.press("ArrowRight");
    await expect(
      page.getByRole("button", { name: "Collapse panel" }),
    ).toBeFocused();
    const member = page.getByRole("button", { name: "54 done", exact: true });
    await member.press("ArrowLeft");
    await expect(parent).toBeFocused();
    await expect(member).toHaveCount(0);
    expect(requests).toEqual([]);
    await tile.focus();
    await page.keyboard.press("k");
    await expect(parent).toBeFocused();
    await page.keyboard.press("j");
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/reviews\/52$/);
    await expect(
      page.getByRole("button", { name: "Review", exact: true }),
    ).toBeFocused();
    await page.keyboard.press("Escape");
    await expect(tile).toBeFocused();
    await expect(page).toHaveURL(/\/reviews$/);
    await page.goBack();
    await expect(
      page.getByRole("region", { name: "Review details" }),
    ).toBeVisible();
    await expect(tile).toHaveAttribute("aria-current", "true");
    await table.click();
    await expect(jobRow(page, 52)).toHaveClass(/selected/);
  });

  test("distinguishes failed, canceled and skipped jobs without a verdict", async ({
    page,
  }) => {
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    const details = page.getByRole("region", { name: "Review details" });
    for (const [id, status] of [
      [48, "failed"],
      [49, "canceled"],
      [8, "skipped"],
    ] as const) {
      const tile = page.getByRole("button", {
        name: `${id} ${status}`,
        exact: true,
      });
      await expect(tile).toBeVisible();
      await tile.focus();
      await expect(
        page.getByRole("tooltip").getByTitle("No verdict"),
      ).toBeVisible();
      await tile.press("Enter");
      await expect(details.getByText(`#${id}`, { exact: true })).toBeVisible();
      await expect(details.getByText(status, { exact: true })).toBeVisible();
      await expect(details.getByTitle("No verdict")).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(tile).toBeFocused();
    }
  });

  test.describe("filtered boundary refresh", () => {
    test.use({ hasTouch: true, viewport: { width: 390, height: 680 } });
    for (const scenario of [
      "toggle",
      "drawer",
      "layout",
      "table opener",
      "history opener",
      "hover",
      "same repo hover",
      "burst hover",
      "reordered hover",
      "resized hover",
      "same repo focus",
      "same repo exit",
      "same repo keyboard",
      "outage",
      "drawer outage",
      "move",
      "retry",
      "stale",
      "removed",
    ]) {
      test(`keeps position and focus on ${scenario}`, async ({ page }) => {
        const size = 50;
        const burst = scenario === "burst hover";
        const reorder = scenario === "reordered hover";
        const resized = scenario === "resized hover";
        const short = reorder || resized;
        const arrivals = burst ? size : short ? 2 : 1;
        const target = burst ? 49 : reorder ? 45 : resized ? 47 : size;
        const sameRepo = scenario.startsWith("same repo");
        const arrivalRepo = reorder ? 2 : sameRepo || burst || resized ? 1 : 3;
        const keyboard = scenario === "same repo keyboard";
        const hover =
          scenario.endsWith("hover") ||
          scenario === "same repo exit" ||
          keyboard;
        const opener = scenario.endsWith("opener");
        const changing = sameRepo || burst ? size - 1 : size;
        const drawer =
          scenario.startsWith("drawer") ||
          scenario === "layout" ||
          scenario === "removed";
        const outage = scenario.endsWith("outage");
        let fail = outage || scenario === "retry" || scenario === "stale";
        const pending = Promise.withResolvers<void>();
        const release = Promise.withResolvers<void>();
        const stream = await holdUpdate(page, size + 1);
        let refreshed = false;
        let opened = false;
        const cursorRequests: string[] = [];
        const refreshes: string[][] = [];
        await page.route("**/api/jobs?**", async (route) => {
          const params = new URL(route.request().url()).searchParams;
          if (params.get("search") !== "abcd") return route.continue();
          // Initial open reconciles once before the event does.
          const total = refreshed ? size + arrivals : size;
          if (opened) refreshed = true;
          const cursor = params.get("cursor");
          // Do not let automatic paging restore the evicted row leader.
          if (cursor && burst) return;
          if (cursor) cursorRequests.push(cursor);
          const retained = params.getAll("retain_id");
          if (total > size && !cursor) {
            refreshes.push(retained);
            if (fail) return route.fulfill({ status: 503 });
            if (scenario === "retry" || scenario === "move") {
              pending.resolve();
              await release.promise;
            }
          }
          const job = (id: number): ReviewJob => {
            const repo =
              id > size ? arrivalRepo : id > (short ? 46 : 25) ? 1 : 2;
            return {
              ...(scenario === "toggle" && id === 1
                ? makePanelParent(id)
                : makeJob(id)),
              repo_id: repo,
              repo_name: "project-" + repo,
              git_ref: "abcd" + id,
              branch:
                scenario === "drawer" && id === 1 && total > size
                  ? "main"
                  : undefined,
              status:
                total === size && (resized ? id >= 48 : id === changing)
                  ? "queued"
                  : "done",
            };
          };
          const rows = Array.from(
            { length: short ? total - 42 : total },
            (_, i) => job(total - i),
          );
          if (scenario === "removed" && total > size) rows.pop();
          await route.fulfill({
            json: jobsPage(rows, {
              limit: Number(params.get("limit")),
              cursor: cursor ?? undefined,
              retain_id: retained.map(Number),
            }),
          });
        });
        await openReviews(page);
        const search = page.getByRole("searchbox", { name: "Search by ref" });
        await search.fill("abcd");
        await search.press("Enter");
        await expect(jobRow(page, size)).toContainText("project-1");
        if (scenario === "table opener") {
          await jobRow(page, 1).click();
          await expect(page).toHaveURL(/\/reviews\/1$/);
        }
        await page.getByRole("radio", { name: "Grid" }).click();
        const region = page.getByRole("region", { name: "Review jobs" });
        await region.evaluate((el) => (el.style.overflowAnchor = "none"));
        const jobButton = (id: number) =>
          region.locator(`[data-job-id="${id}"]`);
        const tile = jobButton(1);
        const first = jobButton(size);
        const hovered = jobButton(target);
        const leading = region.locator("[data-job-id]").first();
        const review = page
          .locator(".review-drawer")
          .getByRole("button", { name: "Review", exact: true });
        const control =
          scenario === "stale" || hover || sameRepo || opener
            ? first
            : scenario === "toggle"
              ? page.getByRole("button", { name: "Expand panel" })
              : tile;
        if (short) await page.setViewportSize({ width: 320, height: 780 });
        else if (drawer || outage || hover)
          await page.setViewportSize({ width: 390, height: 844 });
        if (scenario === "history opener") {
          await tile.tap();
          await expect(review).toBeFocused();
          await page.keyboard.press("Escape");
          await expect(page).toHaveURL(/\/reviews$/);
          await page.goBack();
          await expect(tile).toHaveAttribute("aria-current", "true");
          await review.focus();
        }
        if (opener) {
          await region.evaluate((el) => (el.scrollTop = 0));
        } else if (hover) {
          if (keyboard) await first.focus();
          if (burst) {
            await jobButton(48).press("Enter");
            await expect(review).toBeFocused();
            await jobButton(47).focus();
          }
          await hovered.hover();
          await expect(page.getByRole("tooltip")).toContainText(
            "abcd" + target,
          );
        } else if (drawer) {
          await tile.tap();
          await expect(page).toHaveURL(/\/reviews\/1$/);
          await expect(review).toBeFocused();
          await expect(page.locator(".review-content")).toBeVisible();
          await expect(page.getByRole("tooltip")).toHaveCount(0);
          await region.evaluate((el) => (el.scrollTop = el.scrollHeight));
        } else if (scenario === "move") {
          await page.locator('[data-job-id="2"]').focus();
        } else {
          await control.focus();
          if (sameRepo)
            await expect(page.getByRole("tooltip")).toContainText("abcd50");
        }
        await expect(control).toBeInViewport();
        const top = () =>
          control.evaluate((el) => el.getBoundingClientRect().top);
        let before = await top();
        const scroll = await region.evaluate((el) => el.scrollTop);
        opened = true;
        stream.resolve();
        if (opener) {
          await expect(first).toContainText("done");
          await page.keyboard.press("Escape");
          await expect(tile).toBeFocused();
          expect(refreshes).toEqual([["1"]]);
          return;
        }
        if (sameRepo || hover)
          await expect(jobButton(changing)).toContainText("done");
        if (sameRepo) {
          if (scenario === "same repo focus") {
            await expect(first).toBeFocused();
            await expect(leading).toHaveAttribute("data-job-id", "51");
            const arrowOffset = () =>
              page.getByRole("tooltip").evaluate((tip) => {
                const { left, width } =
                  document.activeElement!.getBoundingClientRect();
                const arrow = getComputedStyle(tip).getPropertyValue(
                  "--kit-tooltip-arrow-x",
                );
                return (
                  tip.getBoundingClientRect().left +
                  parseFloat(arrow) -
                  (left + width / 2)
                );
              });
            await expect.poll(arrowOffset).toBeCloseTo(0, 0);
            return;
          }
          if (keyboard) {
            await expect(leading).toHaveAttribute("data-job-id", "50");
            await page.keyboard.press("k");
            await expect(first).toBeFocused();
            await expect(first).toHaveClass(/highlighted/);
            await page.keyboard.press("j");
            const next = page.locator('[data-job-id="49"]');
            await expect(next).toBeFocused();
            await expect(next).toHaveClass(/highlighted/);
            await expect(leading).toHaveAttribute("data-job-id", "50");
            await page.keyboard.press("Enter");
            await expect(page).toHaveURL(/\/reviews\/49$/);
            await expect(leading).toHaveAttribute("data-job-id", "51");
            await page.keyboard.press("Escape");
            await expect(next).toBeFocused();
            return;
          }
          if (scenario === "same repo exit") {
            await expect(leading).toHaveAttribute("data-job-id", "50");
            await page.mouse.move(0, 0);
            await expect(leading).toHaveAttribute("data-job-id", "51");
            return;
          }
        }
        if (hover) {
          expect(scroll).toBe(0);
          if (burst) {
            expect(refreshes).toEqual([["47", "48", "49"]]);
            await expect(first).toHaveCount(0);
            await expect(jobButton(47)).toBeFocused();
            await expect(page).toHaveURL(/\/reviews\/48$/);
          }
          await expect(page.getByRole("tooltip")).toContainText(
            "abcd" + target,
          );
          await expect(search).toHaveValue("abcd");
          // A locator click would move the pointer to follow the tile.
          await page.mouse.down();
          await page.mouse.up();
          await expect(page).toHaveURL(new RegExp("/reviews/" + target + "$"));
          await expect(leading).toHaveAttribute(
            "data-job-id",
            String(size + arrivals),
          );
          await page.keyboard.press("Escape");
          await expect(hovered).toBeFocused();
          return;
        }
        if (scenario === "move") {
          await pending.promise;
          await page.keyboard.press("j");
          await expect(tile).toBeFocused();
          before = await top();
        }
        const warning = page.getByText("Last known status", { exact: false });
        const retry = page.getByRole("button", {
          name: "Try again",
          exact: true,
        });
        if (scenario === "stale" || outage) {
          await expect(warning).toBeInViewport();
          await expect(retry).toBeInViewport();
          await expect(drawer ? review : control).toBeFocused();
          await expect(control).toBeInViewport({ ratio: 1 });
          return;
        }
        expect(scroll).toBeGreaterThan(0);
        if (fail) {
          await expect(warning).toBeVisible();
          await expect(control).toBeFocused();
          await expect(control).toBeInViewport({ ratio: 1 });
          await expect(first).toContainText("queued");
          fail = false;
          await retry.click();
          await pending.promise;
          expect(refreshes.at(-1)).toContain("1");
          await expect(warning).toBeInViewport();
        }
        release.resolve();
        await expect(region.getByRole("heading").first()).toHaveText(
          "project-3",
        );
        await expect(first).toContainText("done");
        await expect(warning).toHaveCount(0);
        expect(refreshes.at(-1)).toContain("1");
        expect(cursorRequests).toEqual([]);
        await expect(search).toHaveValue("abcd");
        if (scenario === "removed") {
          await page.keyboard.press("Escape");
          await expect(tile).toHaveCount(0);
          await expect(region).toBeFocused();
          return;
        }
        if (drawer) await expect(review).toBeFocused();
        expect(await top()).toBeCloseTo(before, 0);
        expect(await region.evaluate((el) => el.scrollTop)).toBeGreaterThan(
          scroll,
        );
        if (scenario === "layout") {
          await page.getByRole("radio", { name: "Table" }).click();
          await expect(jobRow(page, 1)).toHaveCount(0);
          await page.getByRole("radio", { name: "Grid" }).click();
        }
        if (drawer) await page.keyboard.press("Escape");
        await expect(control).toBeFocused();
        await expect(control).toBeInViewport();
        if (scenario === "toggle") {
          await page.keyboard.press("Tab");
          await expect(tile).toBeFocused();
          await expect(page.getByRole("tooltip")).toContainText("2 ok");
        }
        if (scenario === "move") {
          expect(refreshes[0]).toContain("2");
          expect(refreshes).toHaveLength(2);
        } else if (scenario !== "retry") expect(refreshes).toHaveLength(1);
      });
    }
  });

  test("keeps the first visible tile in place when older jobs wrap above it", async ({
    page,
  }) => {
    await page.setViewportSize({ width: 390, height: 410 });
    const pageReady = Promise.withResolvers<void>();
    let pages = 0;
    await page.route("**/api/jobs?**", async (route) => {
      const cursor = new URL(route.request().url()).searchParams.get("cursor");
      if (!cursor) return route.continue();
      pages++;
      if (cursor === "next")
        return route.fulfill({ json: { jobs: [], has_more: false } });
      await pageReady.promise;
      const response = await route.fetch();
      await route.fulfill({
        json: {
          ...(await response.json()),
          has_more: true,
          next_cursor: "next",
        },
      });
    });
    await openReviews(page);
    await page.getByRole("radio", { name: "Grid" }).click();
    const region = page.getByRole("region", { name: "Review jobs" });
    await region.evaluate((el) => {
      el.style.overflowAnchor = "none";
      el.scrollTop = el.scrollHeight - el.clientHeight - 40;
    });
    const firstVisible = () =>
      region.evaluate((el) => {
        const top = el.getBoundingClientRect().top;
        const tile = Array.from(
          el.querySelectorAll<HTMLElement>("[data-job-id]"),
        ).find((button) => button.getBoundingClientRect().bottom > top)!;
        return {
          id: tile.dataset.jobId,
          top: tile.getBoundingClientRect().top,
        };
      });
    const before = await firstVisible();
    await expect(
      region
        .getByRole("region", { name: "project-beta" })
        .locator(`[data-job-id="${before.id}"]`),
    ).toBeInViewport();
    const scroll = await region.evaluate((el) => el.scrollTop);
    expect(scroll).toBeGreaterThan(0);
    pageReady.resolve();
    await expect(
      page.getByRole("button", { name: "1 done", exact: true }),
    ).toBeVisible();
    await page.evaluate(
      () =>
        new Promise((resolve) =>
          requestAnimationFrame(() => requestAnimationFrame(resolve)),
        ),
    );
    const more = page.getByRole("button", { name: "Load more jobs" });
    await expect(more).toBeVisible();
    expect(pages).toBe(1);
    expect(await firstVisible()).toEqual(before);
    expect(await region.evaluate((el) => el.scrollTop)).toBeGreaterThan(scroll);
    await more.click();
    await expect(olderJobsMarker(page)).toHaveCount(0);
    expect(pages).toBe(2);
  });
});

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
});
