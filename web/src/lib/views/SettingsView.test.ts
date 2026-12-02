import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { WebSettings } from "../api/generated/models";
import { makeAppRuntime, type OwnedAppRuntime } from "../runtime/runtime";
import SettingsView from "./SettingsView.svelte";

const api = vi.hoisted(() => ({
  getWebSettings: vi.fn(),
  putWebSettings: vi.fn(),
}));
const state = vi.hoisted(() => ({
  runtime: null as OwnedAppRuntime | null,
}));

vi.mock("../api/generated/web-ui/web-ui", () => api);
vi.mock("../runtime/context", () => ({
  getAppRuntime: () => state.runtime,
}));

function makeSettings(): WebSettings {
  return {
    revision: "test-revision",
    review: { agent: "codex", model: "", reasoning: "" },
    fix: { agent: "", model: "", reasoning: "" },
    analysis: { agent: "", model: "", reasoning: "" },
    backup: { agent: "", model: "" },
    review_guidelines: "Prefer small functions.",
    exclude_patterns: ["*.lock"],
    review_min_severity: "",
    auto_close_passing_reviews: false,
    overrides: [],
    max_workers: 4,
    job_timeout_minutes: 30,
    prompt_retention_days: 0,
    job_log_retention_days: 14,
    budget: {
      enabled: true,
      daily_limit_cents: 500,
      reserve_floor_cents: 100,
      agent_costs: { codex: 12, "acp.reviewer": 5 },
    },
    pinned_max_workers: 0,
    agents: [
      { name: "codex", available: true },
      { name: "claude-code", available: true },
      { name: "gemini", available: false },
    ],
  };
}

async function renderLoaded(editable = true) {
  render(SettingsView, { props: { editable } });
  return screen.findByRole("button", { name: "Save" });
}

describe("SettingsView", () => {
  beforeEach(() => {
    state.runtime = makeAppRuntime();
    api.getWebSettings.mockResolvedValue(makeSettings());
    api.putWebSettings.mockReset();
  });

  afterEach(() => {
    cleanup();
  });

  it("saves a changed agent and skip pattern after an edit", async () => {
    const save = await renderLoaded();
    expect(save).toBeDisabled();

    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    expect(save).toBeEnabled();

    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    const patterns = screen.getByLabelText("Files to skip");
    expect(patterns).toHaveValue("*.lock");
    await fireEvent.input(patterns, {
      target: { value: "*.lock\n generated/** \n\n" },
    });

    const saved = makeSettings();
    saved.review.agent = "claude-code";
    saved.exclude_patterns = ["*.lock", "generated/**"];
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(save);

    expect(api.putWebSettings).toHaveBeenCalledTimes(1);
    const body = api.putWebSettings.mock.calls[0]?.[0];
    expect(body.review).toEqual({
      agent: "claude-code",
      model: "",
      reasoning: "",
    });
    expect(
      body.exclude_patterns
        .map((pattern: string) => pattern.trim())
        .filter(Boolean),
    ).toEqual(["*.lock", "generated/**"]);
    expect(body.review_guidelines).toBe("Prefer small functions.");
    expect(await screen.findByText("Saved")).toBeInTheDocument();
    expect(patterns).toHaveValue("*.lock\ngenerated/**");
    expect(save).toBeDisabled();
  });

  it("clears one override, restores it on discard, and saves the rest", async () => {
    const initial = makeSettings();
    initial.overrides = [
      {
        key: "review_agent_high",
        label: "Reviews · High reasoning agent",
        value: "codex",
      },
      {
        key: "fix_model_low",
        label: "Fixes · Low reasoning model",
        value: "gpt-mini",
      },
    ];
    api.getWebSettings.mockResolvedValue(initial);
    const save = await renderLoaded();
    const discard = screen.getByRole("button", { name: "Discard" });

    expect(
      screen.getByText("Reviews · High reasoning agent"),
    ).toBeInTheDocument();
    expect(screen.getByText("codex", { selector: "li *" })).toBeInTheDocument();
    expect(screen.getByText("Fixes · Low reasoning model")).toBeInTheDocument();
    expect(screen.getByText("gpt-mini")).toBeInTheDocument();

    await fireEvent.click(
      screen.getByRole("button", {
        name: "Clear Reviews · High reasoning agent",
      }),
    );
    expect(
      screen.queryByText("Reviews · High reasoning agent"),
    ).not.toBeInTheDocument();
    expect(screen.getByText("Fixes · Low reasoning model")).toBeInTheDocument();
    expect(save).toBeEnabled();

    await fireEvent.click(discard);
    expect(
      screen.getByText("Reviews · High reasoning agent"),
    ).toBeInTheDocument();
    expect(save).toBeDisabled();

    await fireEvent.click(
      screen.getByRole("button", {
        name: "Clear Reviews · High reasoning agent",
      }),
    );
    const saved = makeSettings();
    saved.overrides = [initial.overrides[1]!];
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(save);

    expect(api.putWebSettings).toHaveBeenCalledTimes(1);
    expect(api.putWebSettings.mock.calls[0]?.[0].overrides).toEqual([
      {
        key: "fix_model_low",
        label: "Fixes · Low reasoning model",
        value: "gpt-mini",
      },
    ]);
    expect(await screen.findByText("Saved")).toBeInTheDocument();
    expect(
      screen.queryByText("Reviews · High reasoning agent"),
    ).not.toBeInTheDocument();
    expect(save).toBeDisabled();
  });

  it.each([
    ["review", "Reviews default agent: codex", "Reviews default model"],
    ["fix", "Fixes default agent: codex", "Fixes default model"],
    ["analysis", "Analysis default agent: codex", "Analysis default model"],
    ["backup", "Default backup agent: codex", "Backup model"],
  ] as const)(
    "clears the %s model when its agent changes",
    async (key, agentLabel, modelLabel) => {
      const initial = makeSettings();
      if (key === "backup") {
        initial.backup = { agent: "codex", model: "old-model" };
      } else {
        initial[key] = { agent: "codex", model: "old-model", reasoning: "" };
      }
      api.getWebSettings.mockResolvedValue(initial);
      const save = await renderLoaded();
      await fireEvent.click(screen.getByRole("combobox", { name: agentLabel }));
      await fireEvent.click(
        await screen.findByRole("option", { name: "claude-code" }),
      );
      expect(screen.getByRole("textbox", { name: modelLabel })).toHaveValue("");
      api.putWebSettings.mockResolvedValue(initial);
      await fireEvent.click(save);
      expect(api.putWebSettings.mock.calls[0]?.[0][key]).toEqual(
        key === "backup"
          ? { agent: "claude-code", model: "" }
          : { agent: "claude-code", model: "", reasoning: "" },
      );
    },
  );

  it("renders inherited defaults and severity", async () => {
    await renderLoaded();
    expect(
      screen.getByRole("combobox", { name: "Analysis default agent: Default" }),
    ).toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    expect(
      screen.getByRole("combobox", {
        name: "Lowest severity that fails a review: Any severity",
      }),
    ).toBeInTheDocument();
  });

  it.each([400, 409])(
    "keeps the draft after a %s save error",
    async (status) => {
      const save = await renderLoaded();
      await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
      const guidelines = screen.getByLabelText("Review instructions");
      await fireEvent.input(guidelines, { target: { value: "My draft" } });
      api.putWebSettings.mockRejectedValue(
        new Response(
          JSON.stringify({ detail: "Settings could not be saved." }),
          {
            status,
            headers: { "Content-Type": "application/json" },
          },
        ),
      );
      await fireEvent.click(save);
      expect(
        await screen.findByText("Settings could not be saved."),
      ).toBeInTheDocument();
      expect(guidelines).toHaveValue("My draft");
      await waitFor(() => expect(save).toBeEnabled());
      if (status === 409) {
        const updated = makeSettings();
        updated.review_guidelines = "Latest settings";
        api.getWebSettings.mockResolvedValue(updated);
        await fireEvent.click(
          screen.getByRole("button", { name: "Reload settings" }),
        );
        await waitFor(() =>
          expect(screen.getByLabelText("Review instructions")).toHaveValue(
            "Latest settings",
          ),
        );
      }
    },
  );

  it("disables every control for a remote session", async () => {
    const save = await renderLoaded(false);
    expect(
      screen.getByText("Settings can only be changed from this computer."),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    ).toBeDisabled();
    expect(
      screen.getByRole("textbox", { name: "Reviews default model" }),
    ).toBeDisabled();
    expect(save).toBeDisabled();
  });

  it("saves limits, budget prices in cents, and retention", async () => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));

    const workers = screen.getByRole("spinbutton", { name: "Reviews at once" });
    expect(workers).toHaveValue("4");
    await fireEvent.input(workers, { target: { value: "300" } });
    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Daily limit" }),
      { target: { value: "7.25" } },
    );
    await fireEvent.input(screen.getByRole("spinbutton", { name: "codex" }), {
      target: { value: "" },
    });
    const claude = screen.getByRole("spinbutton", { name: "claude-code" });
    expect(claude).toHaveAttribute("placeholder", "No price");
    await fireEvent.input(claude, { target: { value: "0.15" } });
    const prompts = screen.getByRole("spinbutton", { name: "Keep prompts" });
    expect(prompts).toHaveValue("0");
    await fireEvent.input(prompts, { target: { value: "90" } });
    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Keep job logs" }),
      { target: { value: "" } },
    );

    api.putWebSettings.mockResolvedValue(makeSettings());
    await fireEvent.click(save);

    expect(api.putWebSettings.mock.calls[0]?.[0]).toMatchObject({
      max_workers: 300,
      job_timeout_minutes: 30,
      prompt_retention_days: 90,
      job_log_retention_days: 0,
      budget: {
        enabled: true,
        daily_limit_cents: 725,
        reserve_floor_cents: 100,
        agent_costs: { "acp.reviewer": 5, "claude-code": 15 },
      },
    });
  });

  it("adds a price for a repository ACP agent and keeps it after saving", async () => {
    const save = await renderLoaded();
    const discard = screen.getByRole("button", { name: "Discard" });
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    const name = screen.getByRole("textbox", { name: "Agent name" });
    await fireEvent.input(name, { target: { value: " acp.repo-reviewer " } });
    await fireEvent.submit(name.closest("form") as HTMLFormElement);

    const price = screen.getByRole("spinbutton", { name: "acp.repo-reviewer" });
    await waitFor(() => expect(price).toHaveFocus());
    expect(price).toHaveValue("");
    expect(name).toHaveValue("");
    expect(save).toBeDisabled();
    expect(discard).toBeEnabled();

    await fireEvent.input(price, { target: { value: "0.23" } });
    const saved = makeSettings();
    saved.revision = "saved-revision";
    saved.budget.agent_costs["acp.repo-reviewer"] = 23;
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(save);

    expect(api.putWebSettings.mock.calls[0]?.[0].budget.agent_costs).toEqual({
      codex: 12,
      "acp.reviewer": 5,
      "acp.repo-reviewer": 23,
    });
    expect(await screen.findByText("Saved")).toBeInTheDocument();
    expect(
      screen.getByRole("spinbutton", { name: "acp.repo-reviewer" }),
    ).toHaveValue("0.23");
    expect(save).toBeDisabled();
    expect(discard).toBeDisabled();
  });

  it.each(["codex", " acp.reviewer "])(
    "refuses to add %s twice",
    async (value) => {
      await renderLoaded();
      await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
      const name = screen.getByRole("textbox", { name: "Agent name" });
      await fireEvent.input(name, { target: { value } });

      expect(name).toHaveAttribute("aria-invalid", "true");
      expect(name).toHaveAccessibleDescription("Already listed.");
      expect(screen.getByRole("button", { name: "Add agent" })).toBeDisabled();
      expect(
        screen.getAllByRole("spinbutton", { name: value.trim() }),
      ).toHaveLength(1);
    },
  );

  it("removes an added price row on discard and on reload", async () => {
    const save = await renderLoaded();
    const discard = screen.getByRole("button", { name: "Discard" });
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    const name = screen.getByRole("textbox", { name: "Agent name" });
    const add = screen.getByRole("button", { name: "Add agent" });

    await fireEvent.input(name, { target: { value: "acp.repo-reviewer" } });
    await fireEvent.click(add);
    await fireEvent.click(discard);
    expect(
      screen.queryByRole("spinbutton", { name: "acp.repo-reviewer" }),
    ).not.toBeInTheDocument();
    expect(discard).toBeDisabled();

    await fireEvent.input(name, { target: { value: "acp.repo-reviewer" } });
    await fireEvent.click(add);
    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "acp.repo-reviewer" }),
      { target: { value: "0.23" } },
    );
    await fireEvent.input(name, { target: { value: "acp.other" } });
    api.putWebSettings.mockRejectedValue(
      new Response(JSON.stringify({ detail: "Settings changed elsewhere." }), {
        status: 409,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await fireEvent.click(save);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Reload settings" }),
    );

    await waitFor(() =>
      expect(
        screen.queryByRole("spinbutton", { name: "acp.repo-reviewer" }),
      ).not.toBeInTheDocument(),
    );
    expect(screen.getByRole("textbox", { name: "Agent name" })).toHaveValue("");
  });

  it("disables adding a price while routing is off", async () => {
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    const name = screen.getByRole("textbox", { name: "Agent name" });
    await fireEvent.input(name, { target: { value: "acp.repo-reviewer" } });
    await fireEvent.click(
      screen.getByRole("switch", { name: "Route by spend" }),
    );

    expect(name).toBeDisabled();
    expect(name).toHaveValue("acp.repo-reviewer");
    expect(screen.getByRole("button", { name: "Add agent" })).toBeDisabled();
  });

  it("keeps budget values while routing is off", async () => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    await fireEvent.click(
      screen.getByRole("switch", { name: "Route by spend" }),
    );

    const limit = screen.getByRole("spinbutton", { name: "Daily limit" });
    expect(limit).toBeDisabled();
    expect(limit).toHaveValue("5");
    expect(screen.getByRole("spinbutton", { name: "codex" })).toBeDisabled();

    api.putWebSettings.mockResolvedValue(makeSettings());
    await fireEvent.click(save);
    expect(api.putWebSettings.mock.calls[0]?.[0].budget).toEqual({
      enabled: false,
      daily_limit_cents: 500,
      reserve_floor_cents: 100,
      agent_costs: { codex: 12, "acp.reviewer": 5 },
    });
  });

  it.each([
    ["Reviews at once", "4"],
    ["Job timeout", "30"],
  ])("restores an emptied %s field on blur", async (name, saved) => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Keep job logs" }),
      { target: { value: "7" } },
    );

    const field = screen.getByRole("spinbutton", { name });
    await fireEvent.input(field, { target: { value: "" } });
    expect(field).toHaveAttribute("aria-invalid", "true");
    expect(field).toHaveAccessibleDescription("Enter 1 or more.");
    expect(save).toBeDisabled();

    await fireEvent.blur(field);
    expect(field).toHaveValue(saved);
    expect(field).not.toHaveAttribute("aria-invalid", "true");
    expect(save).toBeEnabled();
  });

  it("caps the job timeout at the largest whole-minute duration", async () => {
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));

    const timeout = screen.getByRole("spinbutton", { name: "Job timeout" });
    await fireEvent.input(timeout, { target: { value: "153722868" } });
    await fireEvent.blur(timeout);
    expect(timeout).toHaveValue("153722867");
  });

  it("shows a pinned worker count and keeps a legacy timeout", async () => {
    const initial = makeSettings();
    initial.pinned_max_workers = 2;
    initial.job_timeout_minutes = -1;
    api.getWebSettings.mockResolvedValue(initial);
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));

    const workers = screen.getByRole("spinbutton", { name: "Reviews at once" });
    expect(workers).toBeDisabled();
    expect(workers).toHaveValue("2");
    expect(workers).toHaveAccessibleDescription(
      "Fixed by --workers when the daemon started.",
    );
    const timeout = screen.getByRole("spinbutton", { name: "Job timeout" });
    expect(timeout).toHaveValue("");
    expect(timeout).toHaveAttribute("placeholder", "30");
    expect(timeout).not.toHaveAttribute("aria-invalid", "true");

    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Keep job logs" }),
      { target: { value: "7" } },
    );
    api.putWebSettings.mockResolvedValue(initial);
    await fireEvent.click(save);
    expect(api.putWebSettings.mock.calls[0]?.[0]).toMatchObject({
      max_workers: 4,
      job_timeout_minutes: -1,
      job_log_retention_days: 7,
    });
  });

  it("shows a server rejection of the budget", async () => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Daily limit" }),
      { target: { value: "0" } },
    );
    api.putWebSettings.mockRejectedValue(
      new Response(
        JSON.stringify({ detail: "budget daily limit must be positive" }),
        { status: 400, headers: { "Content-Type": "application/json" } },
      ),
    );
    await fireEvent.click(save);
    expect(
      await screen.findByText("budget daily limit must be positive"),
    ).toBeInTheDocument();
  });

  it("offers a retry when settings fail to load", async () => {
    api.getWebSettings.mockRejectedValueOnce(
      new Response(null, { status: 500 }),
    );
    render(SettingsView, { props: { editable: true } });

    await fireEvent.click(await screen.findByRole("button", { name: "Retry" }));

    expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
  });
});
