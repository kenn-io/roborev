import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { WebRepository, WebSettings } from "../api/generated/models";
import { makeAppRuntime, type OwnedAppRuntime } from "../runtime/runtime";
import { createDaemonStore } from "../stores/roborev/daemon.svelte";
import SettingsView from "./SettingsView.svelte";

const api = vi.hoisted(() => ({
  getWebSettings: vi.fn(),
  putWebSettings: vi.fn(),
  getWebRepositories: vi.fn(),
  addWebRepository: vi.fn(),
  setWebRepositoryPaused: vi.fn(),
  removeWebRepository: vi.fn(),
}));
const state = vi.hoisted(() => ({
  runtime: null as OwnedAppRuntime | null,
  recheck: vi.fn(),
  daemon: null as ReturnType<typeof createDaemonStore> | null,
}));

vi.mock("../api/generated/web-ui/web-ui", () => api);
vi.mock("../stores/context", () => ({
  getReviewStores: () => ({
    roborevDaemon: state.daemon ?? { recheckAgents: state.recheck },
  }),
}));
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
    default_agent: "codex",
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
  // The category list appears once the settings have loaded.
  await screen.findByRole("button", { name: "Repositories" });
}

// The footer mounts only with something to save, so look the button up late.
function saveButton() {
  return screen.getByRole("button", { name: "Save" });
}

describe("SettingsView", () => {
  beforeEach(() => {
    state.runtime = makeAppRuntime();
    api.getWebSettings.mockResolvedValue(makeSettings());
    api.putWebSettings.mockReset();
    state.recheck.mockReset().mockResolvedValue(true);
    state.daemon = null;
  });

  afterEach(() => {
    cleanup();
  });

  it("marks a signed-out agent in the default agent list", async () => {
    const settings = makeSettings();
    settings.agents[1] = {
      name: "claude-code",
      available: true,
      sign_in_needed: true,
    };
    api.getWebSettings.mockResolvedValue(settings);
    await renderLoaded();

    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    expect(
      await screen.findByRole("option", {
        name: "claude-code (sign-in needed)",
      }),
    ).toBeInTheDocument();
    expect(screen.getByRole("option", { name: "codex" })).toBeInTheDocument();
    expect(
      screen.getByRole("option", { name: "gemini (not installed)" }),
    ).toBeInTheDocument();
  });

  it("updates agent sign-in after a pending check", async () => {
    const getStatus = vi
      .fn()
      .mockResolvedValue({ review_agents_checking: true });
    state.daemon = createDaemonStore({
      getStatus,
      runtime: state.runtime!,
      recheckAgents: state.recheck,
    });
    state.daemon.checkHealth();
    await waitFor(() =>
      expect(state.daemon?.getReviewAgentsChecking()).toBe(true),
    );
    await renderLoaded();
    const updated = makeSettings();
    updated.agents[1] = {
      name: "claude-code",
      available: true,
      sign_in_needed: true,
    };
    api.getWebSettings.mockResolvedValue(updated);
    getStatus.mockResolvedValue({ review_agents_checking: false });
    state.daemon.checkHealth();
    await waitFor(() => expect(api.getWebSettings).toHaveBeenCalledTimes(2));
    await fireEvent.click(screen.getByRole("button", { name: "Agents" }));
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    expect(
      await screen.findByRole("option", {
        name: "claude-code (sign-in needed)",
      }),
    ).toBeInTheDocument();
  });

  it("saves a changed agent and skip pattern after an edit", async () => {
    await renderLoaded();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();

    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    expect(saveButton()).toBeEnabled();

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
    await fireEvent.click(saveButton());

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
    expect(saveButton()).toBeDisabled();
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
    await renderLoaded();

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
    expect(saveButton()).toBeEnabled();

    await fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    expect(
      screen.getByText("Reviews · High reasoning agent"),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();

    await fireEvent.click(
      screen.getByRole("button", {
        name: "Clear Reviews · High reasoning agent",
      }),
    );
    const saved = makeSettings();
    saved.overrides = [initial.overrides[1]!];
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(saveButton());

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
    expect(saveButton()).toBeDisabled();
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
      await renderLoaded();
      await fireEvent.click(screen.getByRole("combobox", { name: agentLabel }));
      await fireEvent.click(
        await screen.findByRole("option", { name: "claude-code" }),
      );
      expect(screen.getByRole("textbox", { name: modelLabel })).toHaveValue("");
      api.putWebSettings.mockResolvedValue(initial);
      await fireEvent.click(saveButton());
      expect(api.putWebSettings.mock.calls[0]?.[0][key]).toEqual(
        key === "backup"
          ? { agent: "claude-code", model: "" }
          : { agent: "claude-code", model: "", reasoning: "" },
      );
    },
  );

  it("offers and saves models for the selected backup agent", async () => {
    const settings = makeSettings();
    settings.model_suggestions = {
      codex: ["codex-backup-model"],
      "claude-code": ["claude-backup-model"],
    };
    api.getWebSettings.mockResolvedValue(settings);
    await renderLoaded();

    const picker = () =>
      screen.queryByRole("button", { name: "Choose backup model" });
    expect(picker()).not.toBeInTheDocument();
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Default backup agent: None" }),
    );
    await fireEvent.click(await screen.findByRole("option", { name: "codex" }));

    const input = screen.getByRole("textbox", { name: "Backup model" });
    await fireEvent.input(input, { target: { value: "custom-backup-model" } });
    expect(input).toHaveValue("custom-backup-model");
    await fireEvent.click(picker()!);
    expect(
      screen.queryByRole("menuitemradio", { name: "claude-backup-model" }),
    ).not.toBeInTheDocument();
    await fireEvent.click(
      await screen.findByRole("menuitemradio", { name: "codex-backup-model" }),
    );
    expect(input).toHaveValue("codex-backup-model");

    await fireEvent.click(
      screen.getByRole("combobox", { name: "Default backup agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    expect(input).toHaveValue("");
    await fireEvent.click(picker()!);
    await fireEvent.click(
      await screen.findByRole("menuitemradio", { name: "claude-backup-model" }),
    );
    await fireEvent.click(picker()!);
    await fireEvent.click(
      await screen.findByRole("menuitemradio", { name: "Agent default" }),
    );
    expect(input).toHaveValue("");
    await fireEvent.click(picker()!);
    await fireEvent.click(
      await screen.findByRole("menuitemradio", { name: "claude-backup-model" }),
    );

    settings.backup = { agent: "claude-code", model: "claude-backup-model" };
    api.putWebSettings.mockResolvedValue(settings);
    await fireEvent.click(saveButton());
    expect(api.putWebSettings.mock.calls[0]?.[0].backup).toEqual(
      settings.backup,
    );
    expect(await screen.findByText("Saved")).toBeInTheDocument();
  });

  it("selects a model for the current agent and keeps custom model entry", async () => {
    const settings = makeSettings();
    settings.fix.model = "codex-model";
    settings.model_suggestions = {
      codex: ["codex-model"],
      "claude-code": ["claude-model"],
    };
    api.getWebSettings.mockResolvedValue(settings);
    await renderLoaded();

    const pickModel = (workflow: string) =>
      fireEvent.click(
        screen.getByRole("button", {
          name: `Choose ${workflow} default model`,
        }),
      );
    await pickModel("fixes");
    expect(
      await screen.findByRole("menuitemradio", { name: "codex-model" }),
    ).toBeInTheDocument();
    await fireEvent.click(
      screen.getByRole("menuitemradio", { name: "Configured default" }),
    );
    expect(
      screen.getByRole("textbox", { name: "Fixes default model" }),
    ).toHaveValue("");

    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    const model = screen.getByRole("textbox", {
      name: "Reviews default model",
    });
    await fireEvent.input(model, { target: { value: "custom-model" } });
    expect(model).toHaveValue("custom-model");
    await pickModel("reviews");
    expect(
      screen.queryByRole("menuitemradio", { name: "codex-model" }),
    ).not.toBeInTheDocument();
    await fireEvent.click(
      await screen.findByRole("menuitemradio", { name: "claude-model" }),
    );
    expect(model).toHaveValue("claude-model");
    settings.review = {
      agent: "claude-code",
      model: "claude-model",
      reasoning: "",
    };
    api.putWebSettings.mockResolvedValue(settings);
    await fireEvent.click(saveButton());
    expect(api.putWebSettings.mock.calls[0]?.[0].review).toEqual(
      settings.review,
    );
    expect(api.putWebSettings.mock.calls[0]?.[0].fix.model).toBe("");
    expect(await screen.findByText("Saved")).toBeInTheDocument();
  });

  it.each([
    ["picker", ""],
    ["manual entry", "custom-model"],
  ])(
    "handles analysis model changes from %s when the inherited agent changes",
    async (_source, expected) => {
      const settings = makeSettings();
      settings.default_agent = "claude-code";
      settings.review.agent = "claude-code";
      settings.model_suggestions = {
        codex: ["codex-model"],
        "claude-code": ["claude-model"],
      };
      settings.inherited_analysis_model_agent = "claude-code";
      settings.overrides = [
        {
          key: "fix_backup_model",
          label: "Fixes · Backup model",
          value: "codex-model",
        },
      ];
      api.getWebSettings.mockResolvedValue(settings);
      await renderLoaded();

      const picker = () =>
        screen.queryByRole("button", { name: "Choose analysis default model" });
      await fireEvent.click(
        screen.getByRole("button", { name: "Clear Fixes · Backup model" }),
      );
      await fireEvent.click(picker()!);
      expect(
        await screen.findByRole("menuitemradio", { name: "claude-model" }),
      ).toBeInTheDocument();
      expect(
        screen.queryByRole("menuitemradio", { name: "codex-model" }),
      ).not.toBeInTheDocument();
      await fireEvent.click(
        screen.getByRole("menuitemradio", { name: "claude-model" }),
      );
      for (const [workflow, reasoning] of [
        ["Analysis", "High"],
        ["Reviews", "Low"],
      ]) {
        await fireEvent.click(
          screen.getByRole("combobox", {
            name: `${workflow} reasoning: Default`,
          }),
        );
        await fireEvent.click(
          await screen.findByRole("option", { name: reasoning }),
        );
        expect(picker()).toBeInTheDocument();
        expect(
          screen.getByRole("textbox", { name: "Analysis default model" }),
        ).toHaveValue("claude-model");
      }
      await fireEvent.click(
        screen.getByRole("combobox", {
          name: "Reviews default agent: claude-code",
        }),
      );
      await fireEvent.click(
        await screen.findByRole("option", { name: "Default" }),
      );
      expect(
        screen.getByRole("textbox", { name: "Analysis default model" }),
      ).toHaveValue("claude-model");
      if (expected) {
        await fireEvent.input(
          screen.getByRole("textbox", { name: "Analysis default model" }),
          { target: { value: expected } },
        );
      }
      await fireEvent.click(
        screen.getByRole("combobox", {
          name: "Reviews default agent: Default",
        }),
      );
      await fireEvent.click(
        await screen.findByRole("option", { name: "codex" }),
      );
      expect(picker()).not.toBeInTheDocument();
      expect(
        screen.getByRole("textbox", { name: "Analysis default model" }),
      ).toHaveValue(expected);
      api.putWebSettings.mockResolvedValue(settings);
      await fireEvent.click(saveButton());
      expect(api.putWebSettings.mock.calls[0]?.[0].analysis.model).toBe(
        expected,
      );
    },
  );

  it.each([
    ["review", "Reviews"],
    ["fix", "Fixes"],
  ] as const)(
    "hides model suggestions shared by different %s agents",
    async (key, label) => {
      const settings = makeSettings();
      settings[key] = { agent: "codex", model: "", reasoning: "high" };
      settings.model_suggestions = { codex: ["codex-model"] };
      settings.overrides = [
        {
          key: `${key}_agent_high`,
          label: "High reasoning agent",
          value: "claude-code",
        },
      ];
      api.getWebSettings.mockResolvedValue(settings);
      await renderLoaded();

      const picker = () =>
        screen.queryByRole("button", {
          name: `Choose ${label.toLowerCase()} default model`,
        });
      expect(picker()).not.toBeInTheDocument();
      await fireEvent.click(
        screen.getByRole("button", { name: "Clear High reasoning agent" }),
      );
      expect(picker()).toBeInTheDocument();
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
      await renderLoaded();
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
      await fireEvent.click(saveButton());
      expect(
        await screen.findByText("Settings could not be saved."),
      ).toBeInTheDocument();
      expect(guidelines).toHaveValue("My draft");
      await waitFor(() => expect(saveButton()).toBeEnabled());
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
    await renderLoaded(false);
    expect(
      screen.getByText("Settings can only be changed from this computer."),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    ).toBeDisabled();
    expect(
      screen.getByRole("textbox", { name: "Reviews default model" }),
    ).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("shows the canonical agent's saved price", async () => {
    const settings = makeSettings();
    settings.budget.agent_costs["claude-code"] = 12;
    api.getWebSettings.mockResolvedValue(settings);
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    expect(screen.getByRole("spinbutton", { name: "claude-code" })).toHaveValue(
      "0.12",
    );
  });

  it("saves limits, budget prices in cents, and retention", async () => {
    await renderLoaded();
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
    await fireEvent.click(saveButton());

    expect(api.putWebSettings.mock.calls[0]?.[0]).toMatchObject({
      max_workers: 300,
      job_timeout_minutes: 30,
      prompt_retention_days: 90,
      job_log_retention_days: 0,
      budget: {
        enabled: true,
        daily_limit_cents: 725,
        reserve_floor_cents: 100,
      },
    });
    expect(api.putWebSettings.mock.calls[0]?.[0].budget.agent_costs).toEqual({
      "acp.reviewer": 5,
      "claude-code": 15,
    });
  });

  it("saves, discards, and reloads added agent prices", async () => {
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));
    const name = screen.getByRole("textbox", { name: "Agent name" });
    await fireEvent.input(name, { target: { value: " acp.repo-reviewer " } });
    await fireEvent.submit(name.closest("form") as HTMLFormElement);

    const price = screen.getByRole("spinbutton", { name: "acp.repo-reviewer" });
    await waitFor(() => expect(price).toHaveFocus());
    expect(price).toHaveValue("");
    expect(name).toHaveValue("");
    expect(saveButton()).toBeDisabled();
    const discard = screen.getByRole("button", { name: "Discard" });
    expect(discard).toBeEnabled();

    await fireEvent.input(price, { target: { value: "0.23" } });
    const saved = makeSettings();
    saved.revision = "saved-revision";
    saved.budget.agent_costs["acp.repo-reviewer"] = 23;
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(saveButton());

    expect(api.putWebSettings.mock.calls[0]?.[0].budget.agent_costs).toEqual({
      codex: 12,
      "acp.reviewer": 5,
      "acp.repo-reviewer": 23,
    });
    expect(await screen.findByText("Saved")).toBeInTheDocument();
    expect(
      screen.getByRole("spinbutton", { name: "acp.repo-reviewer" }),
    ).toHaveValue("0.23");
    expect(saveButton()).toBeDisabled();
    expect(discard).toBeDisabled();
    const add = screen.getByRole("button", { name: "Add agent" });

    await fireEvent.input(name, { target: { value: "acp.new" } });
    await fireEvent.click(add);
    await fireEvent.click(discard);
    expect(
      screen.queryByRole("spinbutton", { name: "acp.new" }),
    ).not.toBeInTheDocument();

    await fireEvent.input(name, { target: { value: "acp.new" } });
    await fireEvent.click(add);
    await fireEvent.input(screen.getByRole("spinbutton", { name: "acp.new" }), {
      target: { value: "0.23" },
    });
    await fireEvent.input(name, { target: { value: "acp.other" } });
    api.putWebSettings.mockRejectedValue(new Response(null, { status: 409 }));
    await fireEvent.click(saveButton());
    await fireEvent.click(
      await screen.findByRole("button", { name: "Reload settings" }),
    );

    await waitFor(() =>
      expect(
        screen.queryByRole("spinbutton", { name: "acp.new" }),
      ).not.toBeInTheDocument(),
    );
    expect(screen.getByRole("textbox", { name: "Agent name" })).toHaveValue("");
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
      const price = screen.getByRole("spinbutton", { name: value.trim() });
      const originalPrice = (price as HTMLInputElement).value;
      await fireEvent.submit(name.closest("form") as HTMLFormElement);
      expect(
        screen.getAllByRole("spinbutton", { name: value.trim() }),
      ).toHaveLength(1);
      expect(price).toHaveValue(originalPrice);
    },
  );

  it("keeps budget values while routing is off", async () => {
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

    const limit = screen.getByRole("spinbutton", { name: "Daily limit" });
    expect(limit).toBeDisabled();
    expect(limit).toHaveValue("5");
    expect(screen.getByRole("spinbutton", { name: "codex" })).toBeDisabled();

    api.putWebSettings.mockResolvedValue(makeSettings());
    await fireEvent.click(saveButton());
    expect(api.putWebSettings.mock.calls[0]?.[0].budget).toEqual({
      enabled: false,
      daily_limit_cents: 500,
      reserve_floor_cents: 100,
      agent_costs: { codex: 12, "acp.reviewer": 5 },
    });
  });

  it.each([
    ["Reviews at once", "", "4"],
    ["Job timeout", "", "30"],
    ["Job timeout", "153722868", "153722867"],
  ])("normalizes %s value %s on blur", async (name, input, saved) => {
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Limits" }));

    const field = screen.getByRole("spinbutton", { name });
    await fireEvent.input(field, { target: { value: input } });
    await fireEvent.blur(field);
    expect(field).toHaveValue(saved);
  });

  it("shows a pinned worker count and keeps a legacy timeout", async () => {
    const initial = makeSettings();
    initial.pinned_max_workers = 2;
    initial.job_timeout_minutes = -1;
    api.getWebSettings.mockResolvedValue(initial);
    await renderLoaded();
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

    await fireEvent.input(
      screen.getByRole("spinbutton", { name: "Keep job logs" }),
      { target: { value: "7" } },
    );
    api.putWebSettings.mockResolvedValue(initial);
    await fireEvent.click(saveButton());
    expect(api.putWebSettings.mock.calls[0]?.[0]).toMatchObject({
      max_workers: 4,
      job_timeout_minutes: -1,
      job_log_retention_days: 7,
    });
  });

  it("offers a retry when settings fail to load", async () => {
    api.getWebSettings.mockRejectedValueOnce(
      new Response(null, { status: 500 }),
    );
    render(SettingsView, { props: { editable: true } });

    await fireEvent.click(await screen.findByRole("button", { name: "Retry" }));

    expect(
      await screen.findByRole("button", { name: "Repositories" }),
    ).toBeInTheDocument();
  });
});

describe("SettingsView repositories", () => {
  const app: WebRepository = {
    name: "app",
    review_origin: "example.com/team/app",
    root_path: "/work/app",
    paused: false,
    post_commit_hook: true,
  };
  const lib: WebRepository = {
    name: "lib",
    review_origin: "/work/lib",
    root_path: "/work/lib",
    paused: false,
    post_commit_hook: true,
  };

  beforeEach(() => {
    state.runtime = makeAppRuntime();
    api.getWebSettings.mockResolvedValue(makeSettings());
    api.getWebRepositories.mockResolvedValue({ repositories: [app] });
    api.addWebRepository.mockReset();
    api.setWebRepositoryPaused.mockReset();
    api.removeWebRepository.mockReset();
  });

  afterEach(() => {
    cleanup();
  });

  async function openRepositories(editable = true) {
    await renderLoaded(editable);
    await fireEvent.click(screen.getByRole("button", { name: "Repositories" }));
    await screen.findByText("example.com/team/app");
  }

  it("opens the repositories section directly when the URL hash selects it", async () => {
    window.location.hash = "#repositories";
    try {
      render(SettingsView, { props: { editable: true } });
      expect(
        await screen.findByText("example.com/team/app"),
      ).toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    } finally {
      window.location.hash = "";
    }
  });

  it("lists repositories without the save footer", async () => {
    await openRepositories();
    expect(screen.getByText("app")).toBeInTheDocument();
    expect(screen.getByText("Pause reviews")).toBeInTheDocument();
    expect(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    ).not.toBeChecked();
    expect(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    ).toHaveAccessibleDescription(
      /Pausing skips automatic reviews of new commits.*Commits waiting in a batch when you resume are reviewed with that batch.*Scheduled analysis, goal reviews, and manual reviews continue/,
    );
    expect(
      screen.queryByRole("button", { name: "Save" }),
    ).not.toBeInTheDocument();
  });

  it("filters live origins by name, remote, or path in read-only mode", async () => {
    api.getWebRepositories.mockResolvedValue({
      repositories: [
        app,
        {
          ...app,
          root_path: "/old/linked",
          review_origin: undefined,
          post_commit_hook: false,
        },
        {
          ...lib,
          name: "Library",
          root_path: "/src/module",
          review_origin: "/src/module",
        },
      ],
    });
    await openRepositories(false);
    expect(screen.queryByText("/old/linked")).toBeNull();
    expect(screen.queryByText(/hook is missing/)).toBeNull();
    const search = screen.getByRole("searchbox", {
      name: "Filter repositories",
    });
    await fireEvent.input(search, { target: { value: " TEAM/ " } });
    expect(screen.getByText("example.com/team/app")).toBeInTheDocument();
    expect(screen.queryByText("Library")).toBeNull();
    await fireEvent.input(search, { target: { value: "library" } });
    expect(screen.getByText("/src/module")).toBeInTheDocument();
    expect(screen.queryByText("example.com/team/app")).toBeNull();
    await fireEvent.input(search, { target: { value: "/work/" } });
    expect(screen.getByText("example.com/team/app")).toBeInTheDocument();
    await fireEvent.input(search, { target: { value: "absent" } });
    expect(screen.getByText("No matching repositories.")).toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
    expect(screen.getAllByRole("listitem")).toHaveLength(2);
  });

  it("manages one origin across clones even when filtering by a checkout", async () => {
    const clone = { ...app, root_path: "/clone/app", paused: true };
    const fork = {
      ...app,
      root_path: "/work/fork",
      review_origin: "example.com/other/app",
    };
    api.getWebRepositories.mockResolvedValue({
      repositories: [clone, app, fork],
    });
    await openRepositories();
    expect(screen.getAllByRole("listitem")).toHaveLength(2);
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.queryByText("/clone/app")).toBeNull();
    const search = screen.getByRole("searchbox", {
      name: "Filter repositories",
    });
    await fireEvent.input(search, { target: { value: "/clone/" } });
    expect(screen.getByRole("switch")).not.toBeChecked();
    api.setWebRepositoryPaused.mockResolvedValue({
      repositories: [
        { ...app, paused: true },
        { ...clone, paused: true },
        fork,
      ],
    });
    await fireEvent.click(screen.getByRole("switch"));
    await waitFor(() => expect(screen.getByRole("switch")).toBeChecked());
    await fireEvent.click(screen.getByRole("button", { name: "Remove app" }));
    api.removeWebRepository.mockResolvedValue({ repositories: [fork] });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await screen.findByText("No matching repositories.");
    await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
    expect(screen.getAllByRole("listitem")).toHaveLength(1);
    expect(screen.getByText("example.com/other/app")).toBeInTheDocument();
    expect(screen.getByRole("switch")).not.toBeChecked();
  });

  it("keeps an added repository when the initial load finishes later", async () => {
    let finishLoad!: (value: { repositories: WebRepository[] }) => void;
    api.getWebRepositories.mockImplementationOnce(
      () => new Promise((resolve) => (finishLoad = resolve)),
    );
    await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Repositories" }));
    api.addWebRepository.mockResolvedValue({ repositories: [app, lib] });
    await fireEvent.input(
      screen.getByRole("textbox", { name: "Checkout path" }),
      {
        target: { value: "/work/lib" },
      },
    );
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    await screen.findByText("/work/lib");
    await act(async () => finishLoad({ repositories: [app] }));
    expect(screen.getByText("/work/lib")).toBeInTheDocument();
  });

  it("adds the trimmed path and clears the input", async () => {
    await openRepositories();
    api.addWebRepository.mockResolvedValue({ repositories: [app, lib] });
    const input = screen.getByRole("textbox", { name: "Checkout path" });
    await fireEvent.input(input, { target: { value: "  /work/lib  " } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(api.addWebRepository.mock.calls[0]?.[0]).toEqual({
      path: "/work/lib",
    });
    expect(await screen.findByText("/work/lib")).toBeInTheDocument();
    await waitFor(() => expect(input).toHaveValue(""));
  });

  it("shows the server's reason when adding fails", async () => {
    await openRepositories();
    api.addWebRepository.mockRejectedValue(
      new Response(
        JSON.stringify({
          detail: "This checkout uses a custom Git hooks folder.",
        }),
        { status: 409, headers: { "Content-Type": "application/json" } },
      ),
    );
    const input = screen.getByRole("textbox", { name: "Checkout path" });
    await fireEvent.input(input, { target: { value: "/work/shared" } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(
      await screen.findByText("This checkout uses a custom Git hooks folder."),
    ).toBeInTheDocument();
    expect(input).toHaveValue("/work/shared");
  });

  it("links install Git when Git is missing", async () => {
    await openRepositories();
    api.addWebRepository.mockRejectedValue(
      new Response(
        JSON.stringify({
          detail:
            "Can't add /work/lib. RoboRev can't run Git: install Git from https://git-scm.com/downloads, then restart the daemon with roborev daemon restart and try again.",
        }),
        { status: 400, headers: { "Content-Type": "application/json" } },
      ),
    );
    await fireEvent.input(
      screen.getByRole("textbox", { name: "Checkout path" }),
      { target: { value: "/work/lib" } },
    );
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    const link = await screen.findByRole("link", { name: "install Git" });
    expect(link).toHaveAttribute("href", "https://git-scm.com/downloads");
    expect(link).toHaveAttribute("target", "_blank");
    const notice = screen.getByRole("alert");
    expect(notice).toHaveTextContent(
      "RoboRev can't run Git: install Git, then restart the daemon with roborev daemon restart and try again.",
    );
    expect(notice).not.toHaveTextContent("git-scm.com");
  });

  const missingHook =
    "The post-commit hook is missing. Run roborev init in this checkout to enable automatic reviews.";

  it("warns only for an unpaused repository without a hook", async () => {
    api.getWebRepositories.mockResolvedValue({
      repositories: [
        app,
        { ...lib, post_commit_hook: false },
        {
          name: "docs",
          review_origin: "/work/docs",
          root_path: "/work/docs",
          paused: true,
          post_commit_hook: false,
        },
      ],
    });
    await openRepositories();
    expect(screen.getByText(missingHook).closest("li")).toHaveTextContent(
      "/work/lib",
    );
  });

  it("identifies the clone missing its hook even when another is healthy", async () => {
    api.getWebRepositories.mockResolvedValue({
      repositories: [
        app,
        { ...app, root_path: "/other/app", post_commit_hook: false },
      ],
    });
    await openRepositories();
    expect(screen.getAllByRole("switch")).toHaveLength(1);
    expect(screen.getByText("/other/app")).toBeInTheDocument();
    expect(screen.queryByText("/work/app")).toBeNull();
  });

  it("shows a row error alongside the missing hook warning", async () => {
    api.getWebRepositories.mockResolvedValue({
      repositories: [{ ...app, post_commit_hook: false }],
    });
    await openRepositories();
    api.setWebRepositoryPaused.mockRejectedValue(
      new Response(JSON.stringify({ detail: "The daemon is busy." }), {
        status: 500,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await fireEvent.click(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    );
    const error = await screen.findByText("The daemon is busy.");
    const alert = screen.getByRole("alert");
    expect(alert).toContainElement(error);
    expect(alert).toContainElement(screen.getByText(missingHook));
    expect(alert).toHaveTextContent(app.root_path);
    expect(alert.closest("li")?.querySelectorAll(".kit-notice")).toHaveLength(
      1,
    );
  });

  it("pauses a repository", async () => {
    await openRepositories();
    api.setWebRepositoryPaused.mockResolvedValue({
      repositories: [{ ...app, paused: true }],
    });
    await fireEvent.click(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    );
    expect(api.setWebRepositoryPaused.mock.calls[0]?.[0]).toEqual({
      root_path: "/work/app",
      paused: true,
    });
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Pause reviews in app" }),
      ).toBeChecked(),
    );
  });

  it("keeps both changes when pause responses arrive out of order", async () => {
    api.getWebRepositories.mockResolvedValue({ repositories: [app, lib] });
    await openRepositories();
    let finishApp!: (value: { repositories: WebRepository[] }) => void;
    let finishLib!: (value: { repositories: WebRepository[] }) => void;
    api.setWebRepositoryPaused
      .mockImplementationOnce(
        () => new Promise((resolve) => (finishApp = resolve)),
      )
      .mockImplementationOnce(
        () => new Promise((resolve) => (finishLib = resolve)),
      );
    await fireEvent.click(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    );
    await fireEvent.click(
      screen.getByRole("switch", { name: "Pause reviews in lib" }),
    );
    finishLib({
      repositories: [
        { ...app, paused: true },
        { ...lib, paused: true },
      ],
    });
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Pause reviews in lib" }),
      ).toBeChecked(),
    );
    finishApp({ repositories: [{ ...app, paused: true }, lib] });
    await waitFor(() =>
      expect(
        screen.getByRole("switch", { name: "Pause reviews in app" }),
      ).toBeEnabled(),
    );
    expect(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    ).toBeChecked();
    expect(
      screen.getByRole("switch", { name: "Pause reviews in lib" }),
    ).toBeChecked();
  });

  it("prevents adding while a row change is pending and vice versa", async () => {
    await openRepositories();
    const input = screen.getByRole("textbox", { name: "Checkout path" });
    await fireEvent.input(input, { target: { value: "/work/lib" } });
    let finishPause!: (value: { repositories: WebRepository[] }) => void;
    api.setWebRepositoryPaused.mockImplementationOnce(
      () => new Promise((resolve) => (finishPause = resolve)),
    );
    await fireEvent.click(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    );
    expect(
      screen.getByRole("button", { name: "Add repository" }),
    ).toBeDisabled();
    finishPause({ repositories: [{ ...app, paused: true }] });
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: "Add repository" }),
      ).toBeEnabled(),
    );
    let finishAdd!: (value: { repositories: WebRepository[] }) => void;
    api.addWebRepository.mockImplementationOnce(
      () => new Promise((resolve) => (finishAdd = resolve)),
    );
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    ).toBeDisabled();
    expect(screen.getByRole("button", { name: "Remove app" })).toBeDisabled();
    finishAdd({ repositories: [{ ...app, paused: true }, lib] });
    await screen.findByText("/work/lib");
  });

  it("confirms removal and keeps existing reviews", async () => {
    await openRepositories();
    await fireEvent.click(screen.getByRole("button", { name: "Remove app" }));
    expect(
      await screen.findByText(/Past reviews stay in Reviews/),
    ).toBeInTheDocument();
    api.removeWebRepository.mockResolvedValue({ repositories: [] });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect(api.removeWebRepository.mock.calls[0]?.[0]).toEqual({
      root_path: "/work/app",
    });
    expect(await screen.findByText("No repositories yet.")).toBeInTheDocument();
    expect(
      screen.queryByText(/without catching up later/),
    ).not.toBeInTheDocument();
  });

  it("shows the list read-only for a remote session", async () => {
    await openRepositories(false);
    expect(
      screen.getByRole("textbox", { name: "Checkout path" }),
    ).toBeDisabled();
    expect(
      screen.getByRole("switch", { name: "Pause reviews in app" }),
    ).toBeDisabled();
    expect(screen.getByRole("button", { name: "Remove app" })).toBeDisabled();
  });
});

describe("SettingsView Check again", () => {
  beforeEach(() => {
    state.runtime = makeAppRuntime();
    api.getWebSettings.mockReset().mockResolvedValue(makeSettings());
    api.putWebSettings.mockReset();
    state.recheck.mockReset().mockResolvedValue(true);
  });

  afterEach(() => {
    cleanup();
  });

  const checkButton = () => screen.queryByRole("button", { name: /^Check/ });
  const busy = () => checkButton()?.hasAttribute("disabled") ?? false;

  function deferred<T>() {
    let resolve!: (value: T) => void;
    const promise = new Promise<T>((r) => {
      resolve = r;
    });
    return { promise, resolve };
  }

  async function agentLabels(): Promise<string[]> {
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Fixes default agent: Default" }),
    );
    const labels = (await screen.findAllByRole("option")).map(
      (option) => option.textContent?.trim() ?? "",
    );
    await fireEvent.keyDown(document.activeElement ?? document.body, {
      key: "Escape",
    });
    return labels;
  }

  it("shows only while an agent is not installed and the page is editable", async () => {
    await renderLoaded();
    expect(checkButton()).toBeTruthy();
    cleanup();

    const allAvailable = makeSettings();
    for (const agent of allAvailable.agents) agent.available = true;
    api.getWebSettings.mockResolvedValue(allAvailable);
    await renderLoaded();
    expect(checkButton()).toBeNull();
    cleanup();

    api.getWebSettings.mockResolvedValue(makeSettings());
    await renderLoaded(false);
    expect(checkButton()).toBeNull();
  });

  it("updates the agent labels and keeps unsaved edits", async () => {
    await renderLoaded();
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    expect(saveButton()).toBeEnabled();
    expect(await agentLabels()).toContain("gemini (not installed)");

    const fresh = makeSettings();
    fresh.agents[2]!.available = true;
    api.getWebSettings.mockResolvedValue(fresh);
    api.getWebSettings.mockClear();
    await fireEvent.click(checkButton()!);

    await waitFor(() => expect(checkButton()).toBeNull());
    expect(state.recheck).toHaveBeenCalledTimes(1);
    expect(api.getWebSettings).toHaveBeenCalledTimes(1);
    expect(await agentLabels()).toContain("gemini");
    expect(
      screen.getByRole("combobox", {
        name: "Reviews default agent: claude-code",
      }),
    ).toBeTruthy();
    expect(saveButton()).toBeEnabled();
  });

  it("stays busy until the settings re-read settles", async () => {
    await renderLoaded();
    const reload = deferred<WebSettings>();
    api.getWebSettings.mockReturnValueOnce(reload.promise);
    await fireEvent.click(checkButton()!);

    await waitFor(() => expect(api.getWebSettings).toHaveBeenCalledTimes(2));
    expect(checkButton()).toHaveTextContent("Checking...");
    expect(busy()).toBe(true);

    reload.resolve(makeSettings());
    await waitFor(() => expect(busy()).toBe(false));
    expect(checkButton()).toHaveTextContent("Check again");
  });

  it("shows an error on a failed recheck without re-reading settings", async () => {
    await renderLoaded();
    state.recheck.mockResolvedValue(false);
    await fireEvent.click(checkButton()!);

    expect(
      await screen.findByText("Couldn't check for agents. Try again."),
    ).toBeInTheDocument();
    expect(api.getWebSettings).toHaveBeenCalledTimes(1);
    expect(await agentLabels()).toContain("gemini (not installed)");
  });

  it("drops a re-read that a save has replaced", async () => {
    await renderLoaded();
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    const reload = deferred<WebSettings>();
    api.getWebSettings.mockReturnValueOnce(reload.promise);
    await fireEvent.click(checkButton()!);
    await waitFor(() => expect(api.getWebSettings).toHaveBeenCalledTimes(2));

    const saved = makeSettings();
    saved.review.agent = "claude-code";
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(saveButton());
    await screen.findByText("Saved");

    const stale = makeSettings();
    stale.agents[2]!.available = true;
    reload.resolve(stale);
    await waitFor(() => expect(busy()).toBe(false));
    expect(await agentLabels()).toContain("gemini (not installed)");
  });

  it("keeps the disabled button when a save reports every agent available mid-click", async () => {
    await renderLoaded();
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Reviews default agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    const recheck = deferred<boolean>();
    state.recheck.mockReturnValue(recheck.promise);
    await fireEvent.click(checkButton()!);

    const saved = makeSettings();
    saved.review.agent = "claude-code";
    for (const agent of saved.agents) agent.available = true;
    api.putWebSettings.mockResolvedValue(saved);
    await fireEvent.click(saveButton());
    await screen.findByText("Saved");

    expect(checkButton()).toHaveTextContent("Checking...");
    expect(busy()).toBe(true);
    recheck.resolve(true);
    await waitFor(() => expect(checkButton()).toBeNull());
  });
});
