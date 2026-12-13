<script lang="ts">
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { getAppRuntime } from "../../runtime/context";
  import type { AppExecution } from "../../runtime/runtime";
  import { getReviewStores } from "../../stores/context";
  import { Checkbox, FilterDropdown, SearchInput } from "@kenn-io/kit-ui";
  import RepoTreePicker from "./RepoTreePicker.svelte";
  import { inHostTab } from "../../utils/hosted";

  interface Props {
    disabled?: boolean;
  }
  let { disabled = false }: Props = $props();

  const stores = getReviewStores();
  const jobsStore = stores.roborevJobs;
  const runtime = getAppRuntime();
  // A host tab shows the picker in the top bar.
  const hosted = inHostTab();

  const statusOptions = [
    { value: "", label: "All statuses" },
    { value: "queued", label: "Queued" },
    { value: "running", label: "Running" },
    { value: "done", label: "Done" },
    { value: "failed", label: "Failed" },
    { value: "canceled", label: "Canceled" },
  ];

  // Follows the store, so a cleared search also empties the box.
  let searchValue = $derived(jobsStore?.getFilterSearch() ?? "");
  let searchExecution: AppExecution<void, never> | undefined;

  function setStatusFilter(value: string): void {
    jobsStore?.setFilter("status", value || undefined);
  }

  const statusDetail = $derived.by(() => {
    const current = jobsStore?.getFilterStatus() ?? "";
    if (current === "") return undefined;
    return statusOptions.find((opt) => opt.value === current)?.label;
  });

  const statusSections = $derived.by(() => [
    {
      items: statusOptions.map((opt) => ({
        id: opt.value || "all-statuses",
        label: opt.label,
        active: (jobsStore?.getFilterStatus() ?? "") === opt.value,
        color:
          opt.value === "queued"
            ? "var(--accent-amber)"
            : opt.value === "running"
              ? "var(--accent-blue)"
              : opt.value === "done"
                ? "var(--accent-green)"
                : opt.value === "failed"
                  ? "var(--accent-red)"
                  : opt.value === "canceled"
                    ? "var(--text-muted)"
                    : "var(--accent-blue)",
        closeOnSelect: true,
        onSelect: () => setStatusFilter(opt.value),
      })),
    },
  ]);

  function onSearchInput(value: string): void {
    searchValue = value;
    searchExecution?.interrupt();
    searchExecution = runtime.runCommand(
      Effect.sleep("300 millis").pipe(
        Effect.andThen(
          Effect.sync(() => {
            // Read the box again: Clear filters may have emptied it meanwhile.
            jobsStore?.setFilter("search", searchValue || undefined);
          }),
        ),
      ),
      {
        operation: "apply Roborev search filter",
        safeContext: {},
        onFailure: () => {},
      },
    );
  }

  onDestroy(() => searchExecution?.interrupt());

  function onHideClosedChange(checked: boolean): void {
    jobsStore?.setFilter("hideClosed", checked);
  }

  function onShowAutoDesignChange(checked: boolean): void {
    jobsStore?.setFilter("showAutoDesign", checked);
  }
</script>

<div class="filter-bar" class:filter-bar--hosted={hosted}>
  {#if !hosted}
    <div class:filter-disabled={disabled}>
      <RepoTreePicker />
    </div>
  {/if}

  <FilterDropdown
    label="Filter"
    active={(jobsStore?.getFilterStatus() ?? "") !== ""}
    showBadge={false}
    sections={statusSections}
    title="Filter reviews by status"
    minWidth="170px"
    {disabled}
    {...statusDetail ? { detail: statusDetail } : {}}
  />

  <div class="search-wrap">
    <SearchInput
      bind:value={searchValue}
      size="sm"
      block
      placeholder="Search ref, branch, PR"
      ariaLabel="Search by ref, branch, or pull request"
      oninput={onSearchInput}
      onkeydown={(event) => {
        if (event.key !== "Enter" || event.isComposing || event.repeat) return;
        searchExecution?.interrupt();
        searchExecution = jobsStore?.submitSearch(searchValue);
      }}
      {disabled}
    />
  </div>

  <Checkbox
    class="filter-checkbox"
    checked={jobsStore?.getFilterHideClosed() ?? false}
    label="Hide closed"
    onchange={onHideClosedChange}
    {disabled}
  />

  <Checkbox
    class="filter-checkbox"
    checked={jobsStore?.getFilterShowAutoDesign() ?? false}
    label="Show auto-design"
    onchange={onShowAutoDesignChange}
    {disabled}
  />
</div>

<style>
  .filter-bar {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    flex-wrap: wrap;
  }

  .search-wrap {
    min-width: 160px;
    flex: 1;
    max-width: 280px;
  }

  /* Without the repository picker, the first line is shorter than the
     shortcuts button beside it, which sits low once the filters wrap. This
     makes the line as tall as the button. */
  .filter-bar--hosted .search-wrap {
    margin-block: var(--space-1);
  }

  :global(.filter-checkbox) {
    gap: var(--space-2);
    white-space: nowrap;
    user-select: none;
  }

  :global(.filter-checkbox .kit-checkbox__label) {
    color: var(--text-secondary);
  }

  .filter-disabled {
    pointer-events: none;
    opacity: 0.5;
  }
</style>
