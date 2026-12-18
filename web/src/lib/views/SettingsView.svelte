<script lang="ts">
  import {
    Button,
    Menu,
    MenuContent,
    MenuRadioGroup,
    MenuRadioItem,
    MenuTrigger,
    Notice,
    NumberInput,
    SelectDropdown,
    SettingsLayout,
    SettingsSection,
    TextInput,
    Toggle,
    type SettingsCategory,
    type SelectDropdownOption,
  } from "@kenn-io/kit-ui";
  import ChevronDownIcon from "@lucide/svelte/icons/chevron-down";
  import { onDestroy, tick } from "svelte";

  import {
    executeRoborevRequest,
    isAbortError,
    RoborevHTTPError,
  } from "../api/client";
  import type {
    WebBackupSettings,
    WebSettings,
    WebSettingsOverride,
    WebSettingsUpdate,
    WebWorkflowSettings,
  } from "../api/generated/models";
  import {
    getWebSettings,
    putWebSettings,
  } from "../api/generated/web-ui/web-ui";
  import { getReviewStores } from "../stores/context";
  import RepositoriesSettings from "./settings/RepositoriesSettings.svelte";

  interface Props {
    editable: boolean;
  }
  let { editable }: Props = $props();

  type WorkflowKey = "review" | "fix" | "analysis";
  type RequiredLimit = "max_workers" | "job_timeout_minutes";
  type LimitKey =
    | RequiredLimit
    | "prompt_retention_days"
    | "job_log_retention_days";

  interface Draft {
    revision: string;
    review: WebWorkflowSettings;
    fix: WebWorkflowSettings;
    analysis: WebWorkflowSettings;
    modelPickedFor: Partial<Record<WorkflowKey, string>>;
    backup: WebBackupSettings;
    overrides: WebSettingsOverride[];
    review_guidelines: string;
    exclude_patterns: string;
    review_min_severity: string;
    auto_close_passing_reviews: boolean;
    limits: Record<LimitKey, number | null>;
    budget_enabled: boolean;
    daily_limit: number | null;
    reserve_floor: number | null;
    agent_costs: Record<string, number | null>;
  }

  // The largest whole-minute count a Go time.Duration holds.
  const maxTimeoutMinutes = 153722867;

  const stores = getReviewStores();
  const categories: SettingsCategory[] = [
    { id: "agents", label: "Agents" },
    { id: "reviews", label: "Reviews" },
    { id: "limits", label: "Limits" },
    { id: "repositories", label: "Repositories" },
  ];
  const workflows: { key: WorkflowKey; label: string }[] = [
    { key: "review", label: "Reviews" },
    { key: "fix", label: "Fixes" },
    { key: "analysis", label: "Analysis" },
  ];
  const reasoningLevels: SelectDropdownOption[] = [
    { value: "", label: "Default" },
    { value: "low", label: "Low" },
    { value: "medium", label: "Medium" },
    { value: "high", label: "High" },
    { value: "xhigh", label: "Extra high" },
    { value: "max", label: "Max" },
  ];
  const severityOptions: SelectDropdownOption[] = [
    { value: "", label: "Any severity" },
    { value: "low", label: "Low" },
    { value: "medium", label: "Medium" },
    { value: "high", label: "High" },
    { value: "critical", label: "Critical" },
  ];

  const categoryIds = new Set(categories.map((category) => category.id));
  function hashCategory(): string | null {
    const hash = globalThis.location.hash.replace(/^#/, "");
    return categoryIds.has(hash) ? hash : null;
  }

  let active = $state(hashCategory() ?? "agents");
  const syncHash = () => {
    const next = hashCategory();
    if (next !== null) active = next;
  };
  globalThis.addEventListener("hashchange", syncHash);
  let newAgent = $state("");
  let settings = $state<WebSettings | null>(null);
  let draft = $state<Draft | null>(null);
  let loadError = $state(false);
  let saving = $state(false);
  let saveError = $state<string | null>(null);
  let conflict = $state(false);
  let saved = $state(false);
  let savedTimer: ReturnType<typeof setTimeout> | undefined;
  let requestController: AbortController | undefined;
  // Covers the recheck and the settings re-read after it, which the daemon
  // store's own flag ends before.
  let checking = $state(false);
  let recheckFailed = $state(false);
  // Bumped whenever `settings` is replaced or about to be, so a re-read that
  // started earlier is dropped instead of overwriting newer settings.
  let settingsGeneration = 0;
  let sawAgentCheck = false;
  let previousSignIn = "";
  let agentReloadController: AbortController | undefined;

  $effect(() => {
    const signIn = `${stores.roborevDaemon?.getReviewAgentSignIn?.() ?? ""}\n${stores.roborevDaemon?.getAutomaticReviewAgentSignIn?.() ?? ""}`;
    const signInChanged = previousSignIn !== "" && previousSignIn !== signIn;
    previousSignIn = signIn;
    if (signInChanged) sawAgentCheck = true;
    if (stores.roborevDaemon?.getReviewAgentsChecking?.()) {
      sawAgentCheck = true;
    } else if ((sawAgentCheck || signInChanged) && settings !== null) {
      sawAgentCheck = false;
      void reloadAgents();
    }
  });

  const locked = $derived(!editable || saving);
  const dirty = $derived(
    settings !== null &&
      draft !== null &&
      JSON.stringify(toUpdate(draft, settings)) !==
        JSON.stringify(toUpdate(toDraft(settings), settings)),
  );
  // Check again stays mounted while a click runs, so a save that reports every
  // agent available can't unmount the disabled button.
  const showRecheck = $derived(
    editable &&
      (checking ||
        (settings?.agents.some((agent) => !agent.available) ?? false)),
  );
  const agentOptions = $derived.by(() =>
    settings === null ? [] : agentChoices(settings, "Default"),
  );
  const backupOptions = $derived.by(() =>
    settings === null ? [] : agentChoices(settings, "None"),
  );
  const savedAgents = $derived(
    settings === null
      ? new Set<string>()
      : new Set([
          ...settings.agents.map((agent) => agent.name),
          ...Object.keys(settings.budget.agent_costs),
        ]),
  );
  const pricedAgents = $derived(
    [
      ...new Set([...savedAgents, ...Object.keys(draft?.agent_costs ?? {})]),
    ].sort(),
  );
  // An added row stays blank until priced, so it leaves the saved budget
  // unchanged; Discard still removes it.
  const addedRows = $derived(pricedAgents.length > savedAgents.size);
  const newAgentName = $derived(newAgent.trim());
  const newAgentListed = $derived(pricedAgents.includes(newAgentName));

  load();

  onDestroy(() => {
    globalThis.removeEventListener("hashchange", syncHash);
    requestController?.abort();
    agentReloadController?.abort();
    clearTimeout(savedTimer);
  });

  function toDraft(value: WebSettings): Draft {
    return {
      revision: value.revision,
      review: { ...value.review },
      fix: { ...value.fix },
      analysis: { ...value.analysis },
      modelPickedFor: {},
      backup: { ...value.backup },
      overrides: value.overrides.map((override) => ({ ...override })),
      review_guidelines: value.review_guidelines,
      exclude_patterns: value.exclude_patterns.join("\n"),
      review_min_severity: value.review_min_severity,
      auto_close_passing_reviews: value.auto_close_passing_reviews,
      // An empty field stands for a value of zero or less in the file.
      limits: {
        max_workers: value.max_workers > 0 ? value.max_workers : null,
        job_timeout_minutes:
          value.job_timeout_minutes > 0 ? value.job_timeout_minutes : null,
        prompt_retention_days: value.prompt_retention_days,
        job_log_retention_days: value.job_log_retention_days,
      },
      budget_enabled: value.budget.enabled,
      daily_limit: value.budget.daily_limit_cents / 100,
      reserve_floor: value.budget.reserve_floor_cents / 100,
      agent_costs: Object.fromEntries(
        Object.entries(value.budget.agent_costs).map(([name, cents]) => [
          name,
          cents / 100,
        ]),
      ),
    };
  }

  // An empty worker or timeout field saves the file's value, so a legacy
  // value of zero or less is kept; an empty retention keeps everything.
  function toUpdate(value: Draft, base: WebSettings): WebSettingsUpdate {
    const agentCosts: Record<string, number> = {};
    for (const [name, cost] of Object.entries(value.agent_costs)) {
      if (cost !== null) agentCosts[name] = toCents(cost);
    }
    return {
      max_workers: value.limits.max_workers ?? base.max_workers,
      job_timeout_minutes:
        value.limits.job_timeout_minutes ?? base.job_timeout_minutes,
      prompt_retention_days: value.limits.prompt_retention_days ?? 0,
      job_log_retention_days: value.limits.job_log_retention_days ?? 0,
      budget: {
        enabled: value.budget_enabled,
        daily_limit_cents: toCents(value.daily_limit ?? 0),
        reserve_floor_cents: toCents(value.reserve_floor ?? 0),
        agent_costs: agentCosts,
      },
      revision: value.revision,
      review: { ...value.review },
      fix: { ...value.fix },
      analysis: { ...value.analysis },
      backup: { ...value.backup },
      overrides: value.overrides.map((override) => ({ ...override })),
      review_guidelines: value.review_guidelines,
      exclude_patterns: value.exclude_patterns.split("\n"),
      review_min_severity: value.review_min_severity,
      auto_close_passing_reviews: value.auto_close_passing_reviews,
    };
  }

  function agentChoices(
    value: WebSettings,
    emptyLabel: string,
  ): SelectDropdownOption[] {
    const options: SelectDropdownOption[] = [{ value: "", label: emptyLabel }];
    for (const agent of value.agents) {
      options.push({
        value: agent.name,
        label: !agent.available
          ? `${agent.name} (not installed)`
          : agent.sign_in_needed
            ? `${agent.name} (sign-in needed)`
            : agent.name,
      });
    }
    return options;
  }

  // Keep a value already in the file selectable even when the list lacks it,
  // so the dropdown never shows a different choice than what will be saved.
  function withCurrent(
    options: SelectDropdownOption[],
    current: string,
  ): SelectDropdownOption[] {
    if (options.some((option) => option.value === current)) return options;
    return [...options, { value: current, label: current }];
  }

  function comparableAgent(name: string): string {
    const aliases: Record<string, string> = {
      claude: "claude-code",
      agent: "cursor",
      "grok-build": "grok",
    };
    return Object.hasOwn(aliases, name) ? aliases[name]! : name;
  }

  function modelAgentFor(workflow: WorkflowKey, value: Draft): string {
    if (!settings?.model_suggestions) return "";
    const selected = value[workflow].agent.trim();
    const defaultAgent = settings.default_agent?.trim() || "codex";
    if (workflow !== "analysis") {
      const baseAgent = selected || defaultAgent;
      const agentKey = `${workflow}_agent_`;
      const modelKey = `${workflow}_model_`;
      const legacyLevel: Record<string, string> = {
        low: "fast",
        high: "thorough",
        xhigh: "maximum",
        max: "maximum",
      };
      const conflicts = value.overrides.some(({ key, value: agent }) => {
        if (
          !key.startsWith(agentKey) ||
          comparableAgent(agent.trim()) === comparableAgent(baseAgent)
        ) {
          return false;
        }
        const level = key.slice(agentKey.length);
        return !value.overrides.some(
          ({ key }) =>
            key === modelKey + level || key === modelKey + legacyLevel[level],
        );
      });
      return conflicts ? "" : baseAgent;
    }
    if (selected) {
      const conflicts = settings.analysis_model_override_agents?.some(
        (agent) => comparableAgent(agent) !== comparableAgent(selected),
      );
      return conflicts ? "" : selected;
    }

    // The daemon checks every reasoning level. Only changes to the agents
    // themselves can make inherited analysis suggestions unsafe.
    const reviewAgent = comparableAgent(
      value.review.agent.trim() || defaultAgent,
    );
    const clearedAgentOverride = settings.overrides.some(
      ({ key, value: agent }) =>
        key.startsWith("review_agent_") &&
        comparableAgent(agent.trim()) !== reviewAgent &&
        !value.overrides.some((override) => override.key === key),
    );
    if (
      clearedAgentOverride ||
      reviewAgent !==
        comparableAgent(settings.review.agent.trim() || defaultAgent)
    ) {
      return "";
    }
    return settings.inherited_analysis_model_agent ?? "";
  }

  $effect(() => {
    if (draft === null) return;
    for (const { key } of workflows) {
      const pickedFor = draft.modelPickedFor[key];
      if (
        pickedFor &&
        pickedFor !== comparableAgent(modelAgentFor(key, draft))
      ) {
        draft[key].model = "";
        delete draft.modelPickedFor[key];
      }
    }
  });

  function load(): void {
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    settingsGeneration++;
    loadError = false;
    void executeRoborevRequest(
      "load Roborev settings",
      (signal) => getWebSettings({ signal }),
      controller.signal,
    ).then(
      (result) => {
        if (controller.signal.aborted) return;
        settings = result;
        draft = toDraft(result);
        newAgent = "";
        conflict = false;
        saveError = null;
      },
      (error: unknown) => {
        if (controller.signal.aborted || isAbortError(error)) return;
        loadError = true;
      },
    );
  }

  function save(): void {
    if (draft === null || settings === null || !dirty || locked) return;
    const body = toUpdate(draft, settings);
    settingsGeneration++;
    saving = true;
    saveError = null;
    saved = false;
    clearTimeout(savedTimer);
    requestController?.abort();
    const controller = new AbortController();
    requestController = controller;
    void executeRoborevRequest(
      "save Roborev settings",
      (signal) => putWebSettings(body, { signal }),
      controller.signal,
    )
      .then(
        (result) => {
          if (controller.signal.aborted) return;
          settings = result;
          draft = toDraft(result);
          saved = true;
          savedTimer = setTimeout(() => (saved = false), 3000);
        },
        (error: unknown) => {
          if (controller.signal.aborted || isAbortError(error)) return;
          conflict = error instanceof RoborevHTTPError && error.status === 409;
          saveError =
            error instanceof RoborevHTTPError && error.detail
              ? error.detail
              : "Could not save settings.";
        },
      )
      .finally(() => {
        if (requestController === controller) saving = false;
      });
  }

  // Looks for agents again, then refreshes only the agent list, leaving the
  // draft and any unsaved edits as they are.
  async function recheckAgents(): Promise<void> {
    checking = true;
    recheckFailed = false;
    const generation = settingsGeneration;
    try {
      const ok = (await stores.roborevDaemon?.recheckAgents()) ?? true;
      if (!ok) {
        recheckFailed = true;
        return;
      }
      await reloadAgents(generation);
    } finally {
      checking = false;
    }
  }

  async function reloadAgents(generation = settingsGeneration): Promise<void> {
    agentReloadController?.abort();
    const controller = new AbortController();
    agentReloadController = controller;
    try {
      const result = await executeRoborevRequest(
        "reload Roborev agents",
        (signal) => getWebSettings({ signal }),
        controller.signal,
      );
      if (
        !controller.signal.aborted &&
        settings !== null &&
        generation === settingsGeneration
      ) {
        settings.agents = result.agents;
        if (settings.revision === result.revision) {
          settings.model_suggestions = result.model_suggestions;
          settings.inherited_analysis_model_agent =
            result.inherited_analysis_model_agent;
          settings.analysis_model_override_agents =
            result.analysis_model_override_agents;
        }
      }
    } catch (error) {
      if (!controller.signal.aborted && !isAbortError(error)) {
        recheckFailed = true;
      }
    }
  }

  function discard(): void {
    if (settings === null) return;
    newAgent = "";
    draft = toDraft(settings);
    saveError = null;
  }

  async function addPricedAgent(): Promise<void> {
    const name = newAgentName;
    if (draft === null || !name || newAgentListed) return;
    draft.agent_costs[name] = null;
    newAgent = "";
    await tick();
    document.getElementById(`settings-cost-${name}`)?.focus();
  }

  function clearOverride(key: string): void {
    if (draft === null) return;
    draft.overrides = draft.overrides.filter(
      (override) => override.key !== key,
    );
  }

  function toCents(dollars: number): number {
    return Math.round(dollars * 100);
  }

  // Leaving an emptied field restores its saved positive value.
  function restoreLimit(key: RequiredLimit): void {
    if (draft === null || settings === null) return;
    if (draft.limits[key] === null && settings[key] > 0)
      draft.limits[key] = settings[key];
  }
</script>

{#snippet dollar()}<span class="unit unit--currency">$</span>{/snippet}
{#snippet minutes()}<span class="unit">min</span>{/snippet}
{#snippet days()}<span class="unit">days</span>{/snippet}

{#snippet modelMenu(
  label: string,
  selected: string,
  choices: string[],
  defaultLabel: string,
  selectModel: (model: string) => void,
)}
  <Menu align="end">
    <MenuTrigger
      ariaLabel={`Choose ${label}`}
      title="Choose a model"
      class="agent-grid__model-trigger"
      disabled={locked}
    >
      <ChevronDownIcon size={14} />
    </MenuTrigger>
    <MenuContent ariaLabel={`Choices for ${label}`}>
      <MenuRadioGroup value={selected} onchange={selectModel}>
        <MenuRadioItem value="" closeOnSelect>{defaultLabel}</MenuRadioItem>
        {#each choices as model (model)}
          <MenuRadioItem value={model} closeOnSelect>{model}</MenuRadioItem>
        {/each}
      </MenuRadioGroup>
    </MenuContent>
  </Menu>
{/snippet}

{#if draft !== null && settings !== null}
  {#snippet settingsFooter()}
    <div class="footer">
      <div class="footer__status">
        {#if saveError}
          <Notice
            tone="error"
            variant="inline"
            message={saveError}
            actionLabel={conflict ? "Reload settings" : undefined}
            onaction={load}
          />
        {:else if saved}
          <span class="saved" role="status">Saved</span>
        {/if}
      </div>
      <Button
        label="Discard"
        disabled={!(dirty || addedRows) || locked}
        onclick={discard}
      />
      <Button
        label="Save"
        surface="solid"
        tone="info"
        busy={saving}
        disabled={!dirty || !editable}
        onclick={save}
      />
    </div>
  {/snippet}
  <SettingsLayout
    {categories}
    bind:active
    footer={active === "repositories" ||
    !(dirty || addedRows || saveError || saved)
      ? undefined
      : settingsFooter}
  >
    {#snippet panel(id)}
      {#if !editable}
        <Notice
          variant="inline"
          live={false}
          message="Settings can only be changed from this computer."
        />
      {/if}
      {#if draft !== null && id === "agents"}
        {@const backup = draft.backup}
        {@const backupModelChoices =
          settings?.model_suggestions?.[comparableAgent(backup.agent.trim())] ??
          []}
        <SettingsSection
          title="Agents"
          description="Repository settings can override these defaults."
        >
          {#if showRecheck}
            <div class="agent-refresh">
              <span class="hint">After installing, click Check again.</span>
              <Button
                size="sm"
                tone="neutral"
                surface="outline"
                label={checking ? "Checking..." : "Check again"}
                disabled={checking}
                onclick={recheckAgents}
              />
            </div>
            {#if recheckFailed}
              <Notice
                tone="error"
                variant="inline"
                message="Couldn't check for agents. Try again."
              />
            {/if}
          {/if}
          <div class="agent-grid">
            <div class="agent-grid__head" aria-hidden="true">
              <span></span>
              <span>Default agent</span>
              <span>Default model</span>
              <span>Reasoning</span>
            </div>
            {#each workflows as workflow (workflow.key)}
              {@const value = draft[workflow.key]}
              {@const modelAgent = modelAgentFor(workflow.key, draft)}
              {@const modelChoices =
                settings?.model_suggestions?.[comparableAgent(modelAgent)] ??
                []}
              <div class="agent-grid__row">
                <span class="agent-grid__label">{workflow.label}</span>
                <SelectDropdown
                  class="agent-grid__control agent-grid__agent"
                  title={`${workflow.label} default agent`}
                  value={value.agent}
                  options={withCurrent(agentOptions, value.agent)}
                  disabled={locked}
                  onchange={(agent) => {
                    if (
                      value.agent !== agent &&
                      !draft?.modelPickedFor[workflow.key]
                    ) {
                      value.model = "";
                    }
                    value.agent = agent;
                  }}
                />
                {#snippet modelPicker()}
                  {@render modelMenu(
                    `${workflow.label.toLowerCase()} default model`,
                    value.model,
                    modelChoices,
                    "Configured default",
                    (model) => {
                      value.model = model;
                      if (draft === null) return;
                      if (model) {
                        draft.modelPickedFor[workflow.key] =
                          comparableAgent(modelAgent);
                      } else {
                        delete draft.modelPickedFor[workflow.key];
                      }
                    },
                  )}
                {/snippet}
                <TextInput
                  class="agent-grid__model"
                  ariaLabel={`${workflow.label} default model`}
                  value={value.model}
                  placeholder="Configured default"
                  disabled={locked}
                  block
                  oninput={(model) => {
                    value.model = model;
                    delete draft?.modelPickedFor[workflow.key];
                  }}
                  suffix={modelChoices.length > 0 ? modelPicker : undefined}
                />
                <SelectDropdown
                  class="agent-grid__control agent-grid__reasoning"
                  title={`${workflow.label} reasoning`}
                  value={value.reasoning}
                  options={withCurrent(reasoningLevels, value.reasoning)}
                  disabled={locked}
                  onchange={(reasoning) => (value.reasoning = reasoning)}
                />
              </div>
            {/each}
            <div class="agent-grid__row agent-grid__row--backup">
              <span class="agent-grid__label">
                Default backup agent
                <span class="hint"
                  >Used when the main agent fails or runs out of quota. Workflow
                  and repository backup settings take precedence.</span
                >
              </span>
              <SelectDropdown
                class="agent-grid__control agent-grid__agent"
                title="Default backup agent"
                value={backup.agent}
                options={withCurrent(backupOptions, backup.agent)}
                disabled={locked}
                onchange={(agent) => {
                  if (backup.agent !== agent) backup.model = "";
                  backup.agent = agent;
                }}
              />
              <div class="agent-grid__backup-model">
                <label
                  class="agent-grid__field-label"
                  for="settings-backup-model">Model</label
                >
                {#snippet backupModelPicker()}
                  {@render modelMenu(
                    "backup model",
                    backup.model,
                    backupModelChoices,
                    "Agent default",
                    (model) => (backup.model = model),
                  )}
                {/snippet}
                <TextInput
                  id="settings-backup-model"
                  ariaLabel="Backup model"
                  value={backup.model}
                  placeholder="Agent default"
                  disabled={locked}
                  block
                  oninput={(model) => (backup.model = model)}
                  suffix={backupModelChoices.length > 0
                    ? backupModelPicker
                    : undefined}
                />
              </div>
            </div>
          </div>
          {#if draft.overrides.length > 0}
            <div class="overrides">
              <span class="field__label" id="settings-overrides">Overrides</span
              >
              <ul class="overrides__list" aria-labelledby="settings-overrides">
                {#each draft.overrides as override (override.key)}
                  <li class="overrides__item">
                    <span class="overrides__label">{override.label}</span>
                    <span class="overrides__value">{override.value}</span>
                    <Button
                      label="Clear"
                      ariaLabel={`Clear ${override.label}`}
                      size="sm"
                      disabled={locked}
                      onclick={() => clearOverride(override.key)}
                    />
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
        </SettingsSection>
      {:else if draft !== null && id === "limits"}
        {@const pinned = settings?.pinned_max_workers ?? 0}
        <SettingsSection title="Jobs">
          <div class="row">
            <span class="row__text">
              <label class="field__label" for="settings-workers"
                >Reviews at once</label
              >
              {#if pinned > 0}
                <span class="hint" id="settings-workers-hint"
                  >Fixed by <code>--workers</code> when the daemon started.</span
                >
              {/if}
            </span>
            <NumberInput
              class="number"
              id="settings-workers"
              ariaDescribedby={pinned > 0 ? "settings-workers-hint" : undefined}
              value={pinned > 0 ? pinned : draft.limits.max_workers}
              min={1}
              disabled={locked || pinned > 0}
              oninput={(workers) => {
                if (draft !== null) draft.limits.max_workers = workers;
              }}
              onblur={() => restoreLimit("max_workers")}
            />
          </div>
          <div class="row">
            <label class="field__label" for="settings-timeout"
              >Job timeout</label
            >
            <NumberInput
              class="number"
              id="settings-timeout"
              value={draft.limits.job_timeout_minutes}
              min={1}
              max={maxTimeoutMinutes}
              placeholder="30"
              disabled={locked}
              suffix={minutes}
              oninput={(timeout) => {
                if (draft !== null) draft.limits.job_timeout_minutes = timeout;
              }}
              onblur={() => restoreLimit("job_timeout_minutes")}
            />
          </div>
        </SettingsSection>
        <SettingsSection
          title="Daily budget"
          description="Spend is estimated from recorded job costs and resets at midnight UTC."
        >
          <div class="row">
            <span class="row__text">
              <span class="field__label">Route by spend</span>
              <span class="hint"
                >Eligible reviews move to cheaper priced agents near the limit;
                reviews never stop.</span
              >
            </span>
            <Toggle
              ariaLabel="Route by spend"
              disabled={locked}
              bind:checked={draft.budget_enabled}
            />
          </div>
          <div class="row">
            <label class="field__label" for="settings-daily-limit"
              >Daily limit</label
            >
            <NumberInput
              class="number"
              id="settings-daily-limit"
              value={draft.daily_limit}
              min={0}
              step={0.01}
              disabled={locked || !draft.budget_enabled}
              prefix={dollar}
              oninput={(limit) => {
                if (draft !== null) draft.daily_limit = limit;
              }}
            />
          </div>
          <div class="row">
            <span class="row__text">
              <label class="field__label" for="settings-reserve">Reserve</label>
              <span class="hint"
                >Cheaper agents start being weighed this far below the limit.</span
              >
            </span>
            <NumberInput
              class="number"
              id="settings-reserve"
              value={draft.reserve_floor}
              min={0}
              step={0.01}
              disabled={locked || !draft.budget_enabled}
              prefix={dollar}
              oninput={(reserve) => {
                if (draft !== null) draft.reserve_floor = reserve;
              }}
            />
          </div>
          <div class="costs">
            <span class="row__text">
              <span class="field__label" id="settings-costs">Cost per job</span>
              <span class="hint"
                >A job switches only when its agent and a cheaper one both have
                a price.</span
              >
            </span>
            <ul class="costs__list" aria-labelledby="settings-costs">
              {#each pricedAgents as name (name)}
                <li class="costs__item">
                  <label class="costs__name" for={`settings-cost-${name}`}
                    >{name}</label
                  >
                  <NumberInput
                    class="number"
                    id={`settings-cost-${name}`}
                    value={draft.agent_costs[name] ?? null}
                    min={0}
                    step={0.01}
                    placeholder="No price"
                    disabled={locked || !draft.budget_enabled}
                    prefix={dollar}
                    oninput={(cost) => {
                      if (draft !== null) draft.agent_costs[name] = cost;
                    }}
                  />
                </li>
              {/each}
            </ul>
            <form
              class="costs__item costs__item--add"
              onsubmit={(event) => {
                event.preventDefault();
                void addPricedAgent();
              }}
            >
              <span class="costs__new">
                <TextInput
                  ariaLabel="Agent name"
                  ariaDescribedby={newAgentListed
                    ? "settings-new-agent-error"
                    : undefined}
                  placeholder="Agent name, e.g. acp.reviewer"
                  value={newAgent}
                  invalid={newAgentListed}
                  disabled={locked || !draft.budget_enabled}
                  autocomplete="off"
                  oninput={(name) => (newAgent = name)}
                  block
                />
                {#if newAgentListed}
                  <span class="hint hint--error" id="settings-new-agent-error"
                    >Already listed.</span
                  >
                {/if}
              </span>
              <Button
                class="costs__add"
                type="submit"
                label="Add agent"
                disabled={locked ||
                  !draft.budget_enabled ||
                  !newAgentName ||
                  newAgentListed}
              />
            </form>
          </div>
        </SettingsSection>
        <SettingsSection
          title="Retention"
          description="0 keeps forever. Cleanup runs hourly, so a change applies on its next pass."
        >
          <div class="row">
            <span class="row__text">
              <label class="field__label" for="settings-prompt-retention"
                >Keep prompts</label
              >
              <span class="hint"
                >Removes prompts of finished review and range jobs. Review
                results and prompts supplied with a job are kept. Prompts not
                yet synced are kept while sync is on.</span
              >
            </span>
            <NumberInput
              class="number"
              id="settings-prompt-retention"
              value={draft.limits.prompt_retention_days}
              min={0}
              disabled={locked}
              suffix={days}
              oninput={(retention) => {
                if (draft !== null)
                  draft.limits.prompt_retention_days = retention;
              }}
            />
          </div>
          <div class="row">
            <label class="field__label" for="settings-log-retention"
              >Keep job logs</label
            >
            <NumberInput
              class="number"
              id="settings-log-retention"
              value={draft.limits.job_log_retention_days}
              min={0}
              disabled={locked}
              suffix={days}
              oninput={(retention) => {
                if (draft !== null)
                  draft.limits.job_log_retention_days = retention;
              }}
            />
          </div>
        </SettingsSection>
      {:else if id === "repositories"}
        <RepositoriesSettings {editable} />
      {:else if draft !== null}
        <SettingsSection title="Reviews">
          <div class="field">
            <label class="field__label" for="settings-guidelines"
              >Review instructions</label
            >
            <textarea
              id="settings-guidelines"
              class="textarea"
              rows="6"
              aria-describedby="settings-guidelines-hint"
              disabled={locked}
              bind:value={draft.review_guidelines}
            ></textarea>
            <span class="hint" id="settings-guidelines-hint"
              >Added to every review prompt unless a repository's own
              instructions replace them.</span
            >
          </div>
          <div class="field">
            <label class="field__label" for="settings-exclude"
              >Files to skip</label
            >
            <textarea
              id="settings-exclude"
              class="textarea textarea--mono"
              rows="4"
              spellcheck="false"
              aria-describedby="settings-exclude-hint"
              disabled={locked}
              bind:value={draft.exclude_patterns}
            ></textarea>
            <span class="hint" id="settings-exclude-hint"
              >One file name or glob per line, such as <code>*.lock</code> or
              <code>vendor/**</code>. A repository's own patterns are added to
              these.</span
            >
          </div>
          <div class="row">
            <span class="row__text">
              <span class="field__label"
                >Lowest severity that fails a review</span
              >
              <span class="hint">Lower findings are still reported.</span>
            </span>
            <SelectDropdown
              title="Lowest severity that fails a review"
              value={draft.review_min_severity}
              options={withCurrent(severityOptions, draft.review_min_severity)}
              disabled={locked}
              align="end"
              onchange={(severity) => {
                if (draft !== null) draft.review_min_severity = severity;
              }}
            />
          </div>
          <div class="row">
            <span class="field__label">Close passing reviews</span>
            <Toggle
              ariaLabel="Close passing reviews"
              disabled={locked}
              bind:checked={draft.auto_close_passing_reviews}
            />
          </div>
        </SettingsSection>
      {/if}
    {/snippet}
  </SettingsLayout>
{:else if loadError}
  <div class="placeholder">
    <Notice
      tone="error"
      message="Could not load settings."
      actionLabel="Retry"
      onaction={load}
    />
  </div>
{:else}
  <div class="placeholder" role="status">Loading settings…</div>
{/if}

<style>
  .placeholder {
    display: flex;
    flex: 1;
    align-items: flex-start;
    justify-content: center;
    padding: var(--space-8) var(--space-6);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }

  /* The hint stays on one line beside the button while there's room; on a
     narrow panel the button drops under it instead of squeezing the hint. */
  .agent-refresh {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3) var(--space-4);
    margin-bottom: var(--space-5);
  }

  .agent-refresh .hint {
    font-size: var(--font-size-sm);
  }

  .agent-grid {
    --kit-control-height: 28px;
    --kit-control-font-size: var(--font-size-sm);
    --kit-select-dropdown-max-width: none;

    display: grid;
    grid-template-columns:
      minmax(7rem, auto) minmax(0, 1.3fr) minmax(0, 1.2fr)
      minmax(0, 1fr);
    column-gap: var(--space-4);
    row-gap: var(--space-5);
    align-items: center;
  }

  .agent-grid__head,
  .agent-grid__row {
    display: contents;
  }

  .agent-grid__head span {
    margin-bottom: calc(var(--space-3) - var(--space-5));
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 500;
  }

  .agent-grid__label {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 500;
  }

  .agent-grid__row--backup .agent-grid__label {
    grid-column: 1 / -1;
    margin-top: var(--space-3);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-muted);
  }

  .agent-grid__row--backup .agent-grid__label + :global(*) {
    grid-column: 2;
    align-self: end;
  }

  .agent-grid__backup-model {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
    min-width: 0;
  }

  .agent-grid__field-label {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 500;
  }

  .agent-grid :global(.agent-grid__model-trigger) {
    --kit-menu-trigger-min-height: 20px;
    --kit-menu-trigger-px: 3px;
    --kit-menu-trigger-py: 0px;
    border-color: transparent;
    background: transparent;
    box-shadow: none;
  }

  .agent-grid :global(.agent-grid__control) {
    width: 100%;
    min-width: 0;
  }

  .agent-grid :global(.agent-grid__control button) {
    width: 100%;
  }

  .overrides {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    margin-top: var(--space-3);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-muted);
  }

  .overrides__list {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .overrides__item {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
    gap: var(--space-4);
    align-items: center;
    font-size: var(--font-size-sm);
  }

  .overrides__label {
    min-width: 0;
    color: var(--text-primary);
    overflow-wrap: anywhere;
  }

  .overrides__value {
    min-width: 0;
    color: var(--text-secondary);
    font-family: var(--font-mono);
    overflow-wrap: anywhere;
  }

  .field {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }

  .field__label {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 500;
  }

  .hint {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 400;
    line-height: 1.45;
  }

  .hint--error {
    color: var(--accent-red);
  }

  .hint code {
    font-family: var(--font-mono);
    font-size: 0.95em;
  }

  .textarea {
    box-sizing: border-box;
    width: 100%;
    min-height: 5rem;
    padding: var(--space-3) var(--space-4);
    border: var(--border-width) solid var(--border-control);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    box-shadow: var(--shadow-sunken, none);
    color: var(--text-primary);
    font-family: inherit;
    font-size: var(--font-size-sm);
    line-height: 1.5;
    resize: vertical;
  }

  .textarea--mono {
    font-family: var(--font-mono);
  }

  .textarea:hover:not(:disabled) {
    border-color: var(--border-strong, var(--border-default));
  }

  .textarea:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }

  .textarea:disabled {
    cursor: not-allowed;
    opacity: 0.6;
  }

  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-6);
  }

  .row__text {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    min-width: 0;
  }

  .row :global(.number),
  .costs__item :global(.number),
  .costs__item :global(.costs__add) {
    flex: none;
    width: 8.5rem;
  }

  .row :global(.number input),
  .costs__item :global(.number input) {
    font-variant-numeric: tabular-nums;
  }

  .unit {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  /* The currency sign reads as part of the amount, so it matches the
   * input's size and line box and shares its baseline. */
  .unit--currency {
    font-size: inherit;
    line-height: normal;
  }

  .costs {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    margin-top: var(--space-3);
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-muted);
  }

  .costs__item {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-6);
  }

  .costs__list {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .costs__item--add {
    align-items: flex-start;
    justify-content: flex-start;
    gap: var(--space-3);
  }

  .costs__new {
    display: flex;
    flex: 1;
    flex-direction: column;
    gap: var(--space-1);
    min-width: 0;
  }

  .costs__name {
    min-width: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    overflow-wrap: anywhere;
  }

  .footer {
    display: flex;
    flex: 1;
    align-items: center;
    gap: var(--space-4);
  }

  .footer__status {
    display: flex;
    flex: 1;
    min-width: 0;
    align-items: center;
    justify-content: flex-end;
  }

  .saved {
    color: var(--accent-green);
    font-size: var(--font-size-sm);
    font-weight: 600;
  }

  @media (max-width: 640px) {
    .agent-grid {
      grid-template-columns: minmax(0, 1fr);
      row-gap: var(--space-5);
    }

    .agent-grid__head {
      display: none;
    }

    .agent-grid__row {
      display: grid;
      grid-template-areas:
        "label label"
        "agent reasoning"
        "model model";
      grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
      gap: var(--space-3);
    }

    .agent-grid__row--backup {
      grid-template-areas:
        "label label"
        "agent model";
    }

    .agent-grid__label,
    .agent-grid__row--backup .agent-grid__label {
      grid-area: label;
    }

    .agent-grid__row :global(.agent-grid__agent),
    .agent-grid__row--backup .agent-grid__label + :global(*) {
      grid-area: agent;
    }

    .agent-grid__row :global(.agent-grid__reasoning) {
      grid-area: reasoning;
    }

    .agent-grid__row :global(.agent-grid__model),
    .agent-grid__backup-model {
      grid-area: model;
    }

    .row {
      flex-direction: column;
      align-items: stretch;
      gap: var(--space-3);
    }
  }
</style>
