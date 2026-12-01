<script lang="ts">
  import {
    Button,
    Notice,
    SelectDropdown,
    SettingsLayout,
    SettingsSection,
    TextInput,
    Toggle,
    type SettingsCategory,
    type SelectDropdownOption,
  } from "@kenn-io/kit-ui";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";

  import { executeRoborevRequest, RoborevHTTPError } from "../api/client";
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
  import { getAppRuntime } from "../runtime/context";

  interface Props {
    editable: boolean;
  }
  let { editable }: Props = $props();

  type WorkflowKey = "review" | "fix" | "analysis";

  interface Draft {
    revision: string;
    review: WebWorkflowSettings;
    fix: WebWorkflowSettings;
    analysis: WebWorkflowSettings;
    backup: WebBackupSettings;
    overrides: WebSettingsOverride[];
    review_guidelines: string;
    exclude_patterns: string;
    review_min_severity: string;
    auto_close_passing_reviews: boolean;
  }

  const runtime = getAppRuntime();
  const categories: SettingsCategory[] = [
    { id: "agents", label: "Agents" },
    { id: "reviews", label: "Reviews" },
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

  let active = $state("agents");
  let settings = $state<WebSettings | null>(null);
  let draft = $state<Draft | null>(null);
  let loadError = $state(false);
  let saving = $state(false);
  let saveError = $state<string | null>(null);
  let conflict = $state(false);
  let saved = $state(false);
  let savedTimer: ReturnType<typeof setTimeout> | undefined;
  let request: ReturnType<typeof runtime.runCommand> | undefined;

  const locked = $derived(!editable || saving);
  const dirty = $derived(
    settings !== null &&
      draft !== null &&
      JSON.stringify(toUpdate(draft)) !==
        JSON.stringify(toUpdate(toDraft(settings))),
  );
  const agentOptions = $derived.by(() =>
    settings === null ? [] : agentChoices(settings, "Default"),
  );
  const backupOptions = $derived.by(() =>
    settings === null ? [] : agentChoices(settings, "None"),
  );

  load();

  onDestroy(() => {
    request?.interrupt();
    clearTimeout(savedTimer);
  });

  function toDraft(value: WebSettings): Draft {
    return {
      revision: value.revision,
      review: { ...value.review },
      fix: { ...value.fix },
      analysis: { ...value.analysis },
      backup: { ...value.backup },
      overrides: value.overrides.map((override) => ({ ...override })),
      review_guidelines: value.review_guidelines,
      exclude_patterns: value.exclude_patterns.join("\n"),
      review_min_severity: value.review_min_severity,
      auto_close_passing_reviews: value.auto_close_passing_reviews,
    };
  }

  function toUpdate(value: Draft): WebSettingsUpdate {
    return {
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
        label: agent.available ? agent.name : `${agent.name} (not installed)`,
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

  function load(): void {
    request?.interrupt();
    loadError = false;
    request = runtime.runCommand(
      executeRoborevRequest("load Roborev settings", (signal) =>
        getWebSettings({ signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            settings = result;
            draft = toDraft(result);
            conflict = false;
            saveError = null;
          }),
        ),
      ),
      {
        operation: "load Roborev settings",
        safeContext: {},
        onFailure: () => {
          loadError = true;
        },
      },
    );
  }

  function save(): void {
    if (draft === null || !dirty || locked) return;
    const body = toUpdate(draft);
    saving = true;
    saveError = null;
    saved = false;
    clearTimeout(savedTimer);
    request = runtime.runCommand(
      executeRoborevRequest("save Roborev settings", (signal) =>
        putWebSettings(body, { signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            settings = result;
            draft = toDraft(result);
            saved = true;
            savedTimer = setTimeout(() => (saved = false), 3000);
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            saving = false;
          }),
        ),
      ),
      {
        operation: "save Roborev settings",
        safeContext: {},
        onFailure: (error) => {
          conflict = error instanceof RoborevHTTPError && error.status === 409;
          saveError =
            error instanceof RoborevHTTPError && error.detail
              ? error.detail
              : "Could not save settings.";
        },
      },
    );
  }

  function discard(): void {
    if (settings === null) return;
    draft = toDraft(settings);
    saveError = null;
  }

  function clearOverride(key: string): void {
    if (draft === null) return;
    draft.overrides = draft.overrides.filter(
      (override) => override.key !== key,
    );
  }
</script>

{#if draft !== null && settings !== null}
  <SettingsLayout {categories} bind:active>
    {#snippet panel(id)}
      {#if !editable}
        <Notice
          variant="inline"
          live={false}
          message="Settings can only be changed from this computer."
        />
      {/if}
      {#if draft !== null && id === "agents"}
        <SettingsSection
          title="Agents"
          description="Repository settings can override these defaults."
        >
          <div class="agent-grid">
            <div class="agent-grid__head" aria-hidden="true">
              <span></span>
              <span>Default agent</span>
              <span>Default model</span>
              <span>Reasoning</span>
            </div>
            {#each workflows as workflow (workflow.key)}
              {@const value = draft[workflow.key]}
              <div class="agent-grid__row">
                <span class="agent-grid__label">{workflow.label}</span>
                <SelectDropdown
                  class="agent-grid__control agent-grid__agent"
                  title={`${workflow.label} default agent`}
                  value={value.agent}
                  options={withCurrent(agentOptions, value.agent)}
                  disabled={locked}
                  onchange={(agent) => {
                    if (value.agent !== agent) value.model = "";
                    value.agent = agent;
                  }}
                />
                <TextInput
                  class="agent-grid__model"
                  ariaLabel={`${workflow.label} default model`}
                  value={value.model}
                  placeholder="Configured default"
                  disabled={locked}
                  block
                  oninput={(model) => (value.model = model)}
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
                value={draft.backup.agent}
                options={withCurrent(backupOptions, draft.backup.agent)}
                disabled={locked}
                onchange={(agent) => {
                  if (draft !== null) {
                    if (draft.backup.agent !== agent) draft.backup.model = "";
                    draft.backup.agent = agent;
                  }
                }}
              />
              <div class="agent-grid__backup-model">
                <label
                  class="agent-grid__field-label"
                  for="settings-backup-model">Model</label
                >
                <TextInput
                  id="settings-backup-model"
                  ariaLabel="Backup model"
                  value={draft.backup.model}
                  placeholder="Agent default"
                  disabled={locked}
                  block
                  oninput={(model) => {
                    if (draft !== null) draft.backup.model = model;
                  }}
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
    {#snippet footer()}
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
        <Button label="Discard" disabled={!dirty || locked} onclick={discard} />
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
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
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
