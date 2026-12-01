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
    expect(body.exclude_patterns).toEqual(["*.lock", " generated/** ", "", ""]);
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
    ["review", "Reviews"],
    ["fix", "Fixes"],
    ["analysis", "Analysis"],
  ] as const)(
    "clears the %s model when its agent changes",
    async (key, label) => {
      const initial = makeSettings();
      initial[key] = { agent: "codex", model: "old-model", reasoning: "" };
      api.getWebSettings.mockResolvedValue(initial);
      const save = await renderLoaded();
      await fireEvent.click(
        screen.getByRole("combobox", { name: `${label} default agent: codex` }),
      );
      await fireEvent.click(
        await screen.findByRole("option", { name: "claude-code" }),
      );
      expect(
        screen.getByRole("textbox", { name: `${label} default model` }),
      ).toHaveValue("");
      api.putWebSettings.mockResolvedValue(initial);
      await fireEvent.click(save);
      expect(api.putWebSettings.mock.calls[0]?.[0][key]).toEqual({
        agent: "claude-code",
        model: "",
        reasoning: "",
      });
    },
  );

  it("describes inherited defaults and severity", async () => {
    await renderLoaded();
    expect(
      screen.getByRole("combobox", { name: "Analysis default agent: Default" }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole("textbox", { name: "Analysis default model" }),
    ).toHaveAttribute("placeholder", "Configured default");
    expect(
      screen.getByText(
        /Workflow and repository backup settings take precedence/,
      ),
    ).toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    expect(
      screen.getByRole("combobox", {
        name: "Lowest severity that fails a review: Any severity",
      }),
    ).toBeInTheDocument();
  });

  it("clears the backup model when its agent changes", async () => {
    const initial = makeSettings();
    initial.backup = { agent: "codex", model: "old-model" };
    api.getWebSettings.mockResolvedValue(initial);
    const save = await renderLoaded();
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Default backup agent: codex" }),
    );
    await fireEvent.click(
      await screen.findByRole("option", { name: "claude-code" }),
    );
    expect(screen.getByRole("textbox", { name: "Backup model" })).toHaveValue(
      "",
    );
    api.putWebSettings.mockResolvedValue(initial);
    await fireEvent.click(save);
    expect(api.putWebSettings.mock.calls[0]?.[0].backup).toEqual({
      agent: "claude-code",
      model: "",
    });
  });

  it("keeps the draft and shows the daemon's message when saving fails", async () => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    const guidelines = screen.getByLabelText("Review instructions");
    await fireEvent.input(guidelines, { target: { value: "Be strict." } });

    api.putWebSettings.mockRejectedValue(
      new Response(JSON.stringify({ detail: "invalid review_reasoning" }), {
        status: 400,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await fireEvent.click(save);

    expect(
      await screen.findByText("invalid review_reasoning"),
    ).toBeInTheDocument();
    expect(guidelines).toHaveValue("Be strict.");
    await waitFor(() => expect(save).toBeEnabled());
  });

  it("keeps a stale draft until the user reloads", async () => {
    const save = await renderLoaded();
    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    const guidelines = screen.getByLabelText("Review instructions");
    await fireEvent.input(guidelines, { target: { value: "My draft" } });
    api.putWebSettings.mockRejectedValue(
      new Response(JSON.stringify({ detail: "Settings changed." }), {
        status: 409,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await fireEvent.click(save);
    expect(await screen.findByText("Settings changed.")).toBeInTheDocument();
    expect(guidelines).toHaveValue("My draft");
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
  });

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

  it("offers a retry when settings fail to load", async () => {
    api.getWebSettings.mockRejectedValueOnce(
      new Response(null, { status: 500 }),
    );
    render(SettingsView, { props: { editable: true } });

    await fireEvent.click(await screen.findByRole("button", { name: "Retry" }));

    expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
  });
});
