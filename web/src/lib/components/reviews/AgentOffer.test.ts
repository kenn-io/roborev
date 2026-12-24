import { fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { WebSettings } from "../../api/generated/models";
import { httpFailure, makeSettings } from "../../testing/fixtures";
import AgentOffer from "./AgentOffer.svelte";

const state = vi.hoisted(() => ({
  editSettings: true,
  rechecking: false,
  getSettings: vi.fn(),
  putSettings: vi.fn(),
}));

vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebSettings: state.getSettings,
  putWebSettings: state.putSettings,
}));

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ editSettings: state.editSettings }),
    roborevDaemon: {
      isRechecking: () => state.rechecking,
    },
  }),
}));

const switchError = "Couldn't switch the review agent. Try again.";
const override = (key: string, value: string) => ({ key, label: key, value });

function offerSettings(
  reviewAgent = "codex",
  offered: Partial<{ available: boolean; sign_in_needed: boolean }> = {},
  extra: Partial<WebSettings> = {},
): WebSettings {
  return makeSettings({
    review: { agent: reviewAgent, model: "gpt-test", reasoning: "high" },
    default_agent: "codex",
    agents: [
      { name: "codex", available: true, sign_in_needed: true },
      { name: "claude-code", available: true, ...offered },
    ],
    overrides: [],
    ...extra,
  });
}

const offerButton = (agent = "claude-code") =>
  screen.findByRole("button", { name: `Review with ${agent}` });

describe("AgentOffer", () => {
  beforeEach(() => {
    state.editSettings = true;
    state.rechecking = false;
    state.getSettings.mockReset().mockResolvedValue(offerSettings());
    state.putSettings.mockReset().mockResolvedValue({});
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it.each([
    {
      from: "codex",
      offered: "claude-code",
      current: offerSettings(
        "codex",
        {},
        {
          model_suggestions: { codex: ["previous-model"] },
          inherited_analysis_model_agent: "codex",
          analysis_model_override_agents: ["codex"],
        },
      ),
      kept: [
        override("review_agent_low", "gemini"),
        override("review_backup_agent", "codex"),
        override("review_backup_model", "gpt-test"),
        override("fix_model_fast", "gpt-test"),
        override("fix_agent_high", "codex"),
      ],
      dropped: [
        override("review_model_low", "gemini-test"),
        override("review_model_medium", "gpt-test"),
        override("review_model_high", "gpt-test"),
      ],
    },
    {
      from: "claude-code",
      offered: "codex",
      current: offerSettings(
        "",
        {},
        {
          default_agent: "claude",
          agents: [
            { name: "codex", available: true },
            { name: "claude-code", available: true, sign_in_needed: true },
          ],
        },
      ),
      kept: [
        override("review_agent_medium", "codex"),
        override("review_backup_agent", "claude"),
        override("fix_agent_high", "claude"),
      ],
      dropped: [
        override("review_model_fast", "opus-test"),
        override("review_model_max", "opus-test"),
      ],
    },
  ])(
    "switches from $from to $offered, preserving non-model overrides and dropping read-only fields",
    async ({ from, offered, current, kept, dropped }) => {
      state.getSettings.mockResolvedValue({
        ...current,
        overrides: [...kept, ...dropped],
      });
      const onswitched = vi.fn();
      render(AgentOffer, {
        props: {
          signIn: `${from} isn't signed in. Sign in to its CLI.`,
          onswitched,
        },
      });

      const button = await offerButton(offered);
      expect(button).toBeEnabled();
      expect(
        screen.getByText(
          `${offered} is also installed. Reviewing with it makes it your ` +
            "default review agent and clears your review model settings.",
        ),
      ).toBeInTheDocument();
      await fireEvent.click(button);

      await vi.waitFor(() =>
        expect(onswitched).toHaveBeenCalledExactlyOnceWith(offered),
      );
      const update = state.putSettings.mock.calls[0]?.[0];
      expect(update.review).toEqual({
        agent: offered,
        model: "",
        reasoning: "high",
      });
      expect(update.overrides).toEqual(kept);
      expect(update).not.toHaveProperty("model_suggestions");
      expect(update).not.toHaveProperty("inherited_analysis_model_agent");
      expect(update).not.toHaveProperty("analysis_model_override_agents");
    },
  );

  it.each(["codex", ""])(
    "offers to switch when reviews inherit the default agent %j",
    async (defaultAgent) => {
      state.getSettings.mockResolvedValue(
        offerSettings("", {}, { default_agent: defaultAgent }),
      );
      render(AgentOffer, {
        props: { signIn: "codex isn't signed in. Run `codex login`." },
      });

      expect(await offerButton()).toBeEnabled();
    },
  );

  it("calls onswitched without PUT when the offered agent is already the default at click time", async () => {
    const onswitched = vi.fn();
    render(AgentOffer, {
      props: {
        signIn: "codex isn't signed in. Run `codex login`.",
        onswitched,
      },
    });
    const button = await offerButton();
    state.getSettings.mockResolvedValue(offerSettings("claude"));

    await fireEvent.click(button);

    await vi.waitFor(() =>
      expect(onswitched).toHaveBeenCalledExactlyOnceWith("claude-code"),
    );
    expect(state.putSettings).not.toHaveBeenCalled();
  });

  it.each([
    ["explicit default", offerSettings("gemini")],
    ["inherited default", offerSettings("", {}, { default_agent: "gemini" })],
  ])(
    "drops the offer without saving when the %s changed after rendering",
    async (_, updated) => {
      const onswitched = vi.fn();
      render(AgentOffer, {
        props: {
          signIn: "codex isn't signed in. Run `codex login`.",
          onswitched,
        },
      });
      const button = await offerButton();
      state.getSettings.mockResolvedValue(updated);

      await fireEvent.click(button);

      await vi.waitFor(() => expect(button).not.toBeInTheDocument());
      expect(state.putSettings).not.toHaveBeenCalled();
      expect(onswitched).not.toHaveBeenCalled();
    },
  );

  it("reports a save failure and lets the user retry", async () => {
    state.putSettings.mockRejectedValue(httpFailure(409, "stale revision"));
    const onswitched = vi.fn();
    render(AgentOffer, {
      props: {
        signIn: "codex isn't signed in. Run `codex login`.",
        onswitched,
      },
    });

    await fireEvent.click(await offerButton());

    expect(await screen.findByText(switchError)).toBeInTheDocument();
    expect(await offerButton()).toBeEnabled();
    expect(onswitched).not.toHaveBeenCalled();
  });

  const levelNames = (agent: string, from = agent) =>
    offerSettings(
      "",
      {},
      {
        default_agent: from,
        agents: ["codex", "claude-code"].map((name) => ({
          name,
          available: true,
          sign_in_needed: name === from,
        })),
        overrides: [override("review_agent_high", agent)],
      },
    );

  it.each<[string, WebSettings, string?]>([
    [
      "the other agent is missing",
      offerSettings("codex", { available: false }),
    ],
    [
      "the other agent is signed out",
      offerSettings("codex", { sign_in_needed: true }),
    ],
    [
      "the failed agent is signed in again",
      offerSettings(
        "codex",
        {},
        {
          agents: [
            { name: "codex", available: true },
            { name: "claude-code", available: true },
          ],
        },
      ),
    ],
    ["a third agent is the default", offerSettings("gemini")],
    [
      "an inherited default is a third agent",
      offerSettings("", {}, { default_agent: "gemini" }),
    ],
    ["the other agent is already the default", offerSettings("claude-code")],
    ["the signed-out agent is a third one", offerSettings("gemini"), "gemini"],
    ["a reasoning level names codex", levelNames("codex")],
    [
      "a reasoning level names claude-code",
      levelNames("claude-code"),
      "claude-code",
    ],
    [
      "a reasoning level names claude",
      levelNames("claude", "claude-code"),
      "claude-code",
    ],
  ])("has no switch button when %s", async (_, current, from = "codex") => {
    state.getSettings.mockResolvedValue(current);
    render(AgentOffer, {
      props: { signIn: `${from} isn't signed in. Sign in to its CLI.` },
    });
    await new Promise((resolve) => setTimeout(resolve));

    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
    expect(screen.queryByText(/is also installed/)).toBeNull();
  });

  it("skips loading settings when editSettings is false", async () => {
    state.editSettings = false;
    render(AgentOffer, {
      props: { signIn: "codex isn't signed in. Run `codex login`." },
    });
    await new Promise((resolve) => setTimeout(resolve));

    expect(state.getSettings).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
  });
});
