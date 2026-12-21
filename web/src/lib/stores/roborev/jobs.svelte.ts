import { Setting, type SettingCodec } from "@kenn-io/kit-ui";
import { SvelteMap, SvelteSet } from "svelte/reactivity";
import {
  executeRoborevRequest,
  isAbortError,
  linkAbortController,
  retryIdempotentRead,
  RoborevHTTPError,
  RoborevStreamError,
} from "../../api/client";
import {
  cancelJob as cancelJobRequest,
  listJobs,
  rerunJob as rerunJobRequest,
} from "../../api/generated/jobs/jobs";
import type {
  CancelJobOutputBody,
  JobStats,
  ListJobsParams,
  ReviewJob,
} from "../../api/generated/models";
import { isPanelParent } from "../../utils/roborev-panel";
import { reportCoreAction } from "../../utils/app-opened";
import {
  createRoborevWorkflow,
  makeRoborevOwner,
  RoborevMutationError,
  roborevMutationFailureMessage,
  RoborevResponseError,
  type RoborevWorkflow,
} from "./workflow";
import { type DaemonLoadFailure, describeFailure } from "./daemon.svelte";

type CancelJobResponse = CancelJobOutputBody;
type ListJobsQuery = ListJobsParams;
type JobOrder = readonly Pick<ReviewJob, "id">[];

export interface JobsStoreOptions {
  api?: {
    readonly cancelJob: typeof cancelJobRequest;
    readonly listJobs: typeof listJobs;
    readonly rerunJob: typeof rerunJobRequest;
  };
  pageSize?: number;
  maxLoadedJobs?: number;
  workflow?: RoborevWorkflow;
  owner?: string;
  navigate: (jobId?: number) => void;
  onError?: (msg: string) => void;
}

export interface JobStatusCounts {
  queued: number;
  running: number;
  done: number;
  failed: number;
}

export interface CancelableSearch {
  readonly abort: () => void;
  readonly promise: Promise<void>;
}

interface JobsAuthority {
  readonly jobs: ReadonlyArray<ReviewJob>;
  readonly hasMore: boolean;
  readonly nextCursor: string | undefined;
  readonly stats: JobStats;
  readonly filteredStatusCounts: JobStatusCounts | undefined;
  readonly countScope: string;
  readonly queryScope: string;
  readonly retained: ReadonlyArray<ReviewJob>;
}

export type SortColumn =
  | "id"
  | "repo"
  | "closed"
  | "status"
  | "verdict"
  | "agent"
  | "review_type"
  | "elapsed"
  | "cost"
  | "findings"
  | "enqueued_at";
type SortDirection = "asc" | "desc";
type StringFilterKey = "repo" | "branch" | "status" | "search" | "jobType";
type BooleanFilterKey = "hideClosed" | "showAutoDesign";
type FilterKey = StringFilterKey | BooleanFilterKey;

const HIDE_CLOSED_STORAGE_KEY = "roborev:web:hideClosed";
const SHOW_AUTO_DESIGN_STORAGE_KEY = "roborev:web:showAutoDesign";
// Numeric and time columns open largest or newest first.
const DESCENDING_FIRST = new Set<SortColumn>([
  "id",
  "elapsed",
  "cost",
  "findings",
  "enqueued_at",
]);
const booleanFilterPreferences = $state<Record<BooleanFilterKey, boolean>>({
  hideClosed: false,
  showAutoDesign: false,
});
const booleanFilterSubscribers = new Map<symbol, () => void>();
const booleanCodec: SettingCodec<boolean> = {
  parse: (text) => (text === "1" ? true : text === "0" ? false : undefined),
  format: (value) => (value ? "1" : "0"),
};
const savedFilters: Partial<Record<BooleanFilterKey, Setting<boolean>>> = {};

function notifyBooleanFilterSubscribers(origin?: symbol): void {
  for (const [owner, refresh] of booleanFilterSubscribers) {
    if (owner !== origin) refresh();
  }
}

function hydrateBooleanFilterPreferences(): void {
  savedFilters.hideClosed = new Setting(
    HIDE_CLOSED_STORAGE_KEY,
    false,
    booleanCodec,
  );
  savedFilters.showAutoDesign = new Setting(
    SHOW_AUTO_DESIGN_STORAGE_KEY,
    false,
    booleanCodec,
  );
  const hideClosed = savedFilters.hideClosed!.value;
  const showAutoDesign = savedFilters.showAutoDesign!.value;
  if (
    hideClosed === booleanFilterPreferences.hideClosed &&
    showAutoDesign === booleanFilterPreferences.showAutoDesign
  ) {
    return;
  }
  booleanFilterPreferences.hideClosed = hideClosed;
  booleanFilterPreferences.showAutoDesign = showAutoDesign;
  notifyBooleanFilterSubscribers();
}

function setBooleanFilterPreference(
  key: BooleanFilterKey,
  value: boolean,
  origin: symbol,
): void {
  if (booleanFilterPreferences[key] === value) return;
  booleanFilterPreferences[key] = value;
  savedFilters[key]!.set(value);
  notifyBooleanFilterSubscribers(origin);
}

/** A failed setup action, with Retry when another try can work. */
export type RepositoryReviewFailure = {
  message: string;
  retry?: () => void;
  /** The unanswered review request that Retry resends. */
  requestID?: string;
};

export function createJobsStore(opts: JobsStoreOptions) {
  const { pageSize = 50, maxLoadedJobs = 10_000 } = opts;
  const api = opts.api ?? {
    cancelJob: cancelJobRequest,
    listJobs,
    rerunJob: rerunJobRequest,
  };
  const ownsWorkflow = opts.workflow === undefined;
  const workflow = opts.workflow ?? createRoborevWorkflow();
  const owner = opts.owner ?? makeRoborevOwner("roborev-jobs");
  const filterOwner = Symbol(owner);
  let disposed = false;

  if (booleanFilterSubscribers.size === 0) hydrateBooleanFilterPreferences();

  // State
  let jobs = $state<ReviewJob[]>([]);
  let loading = $state(false);
  // Identifies the request that set `loading`. A replaced request finishes
  // after its successor starts and must not clear the successor's flag.
  let loadingRequest = 0;
  let hasMore = $state(false);
  let allResultsLoaded = $state(true);
  let nextCursor: string | undefined;
  const emptyStats: JobStats = {
    queued: 0,
    running: 0,
    done: 0,
    failed: 0,
    canceled: 0,
    skipped: 0,
    closed: 0,
    open: 0,
  };
  let stats = $state<JobStats>(emptyStats);
  let filteredStatusCounts = $state<JobStatusCounts | undefined>(undefined);
  let filteredStatusCountsScope: string | undefined;
  let storeError = $state.raw<DaemonLoadFailure | null>(null);
  let loadMoreError = $state<string | null>(null);
  // A sort change replaces the rows with a fresh first page. Until a load
  // publishes rows in the new order, the header names a sort the rows do
  // not show yet; sortError holds the failure of that reload.
  let sortPending = $state(false);
  let sortError = $state<string | null>(null);
  let selectedJobId = $state<number | undefined>(undefined);
  let selectedReviewRevision = $state(0);
  let highlightedJobId = $state<number | undefined>(undefined);
  let rerunningJobIds = $state<Set<number>>(new Set());
  const pendingRepositoryReviews = new SvelteSet<string>();
  // Kept here so a failure outlives the setup page that started the review.
  const repositoryReviewFailures = new SvelteMap<
    string,
    RepositoryReviewFailure
  >();
  let loadedLimit = pageSize;
  // Retained jobs never advance the page cursor or increase loadedLimit.
  let retained = $state<ReviewJob[]>([]);
  const gridJobs = $derived(retained.length ? [...jobs, ...retained] : jobs);
  let readGridAnchor: (() => (number | undefined)[]) | undefined;
  const listedJobs = () => (readGridAnchor ? gridJobs : jobs);
  let gridOpener: { id: number; parent?: number } | undefined;

  // The drawer survives a layout switch. Keep just its row in reserve
  // while Table navigates the ordinary page.
  function openerRow() {
    return gridOpener?.parent ?? gridOpener?.id;
  }

  function retainedRows(rows: readonly ReviewJob[]) {
    return readGridAnchor
      ? [...rows]
      : rows.filter((job) => job.id === openerRow());
  }

  function trackGridAnchor(read: NonNullable<typeof readGridAnchor>) {
    readGridAnchor = read;
    return () => {
      readGridAnchor = undefined;
      if (retained.length) {
        retained = retainedRows(retained);
        adjustHiddenHighlight();
      }
    };
  }

  function gridRetention() {
    if ((!readGridAnchor && !gridOpener) || pageScope !== filterScope()) return;
    const ids = new Set<number>();
    for (const id of new Set(readGridAnchor?.() ?? [openerRow()])) {
      if (id !== undefined) ids.add(getPanelParentForMemberId(id)?.id ?? id);
    }
    if (ids.size) return [...ids];
  }

  let jobsAuthorityGeneration = 0;
  let publishedJobsRevision = 0;
  let publishedJobsAuthority = $state.raw<JobsAuthority | undefined>(undefined);
  // filterScope() of the rows and cursor in `jobs`. A page loaded for an
  // older filter or sort must not continue or extend the current list.
  let pageScope: string | undefined;

  // Filters
  let filterRepo = $state<string | undefined>(undefined);
  let filterBranch = $state<string | undefined>(undefined);
  let filterStatus = $state<string | undefined>(undefined);
  // A new object on every write, so clearing an already empty search still
  // reaches the search box and drops what was typed there.
  let filterSearch = $state.raw<{ value?: string | undefined }>({});
  let filterJobType = $state<string | undefined>(undefined);

  // Sorting runs in the daemon. Every list request carries the sort, and
  // pages arrive in that order.
  let sortColumn = $state<SortColumn>("enqueued_at");
  let sortDirection = $state<SortDirection>("desc");

  // Panel expansion, keyed by panel_run_uuid. Member lists are cached per
  // run and refreshed alongside the listing so SSE-driven reloads keep
  // expanded panels live.
  let expandedPanels = $state<Record<string, boolean>>({});
  let panelMembers = $state<Record<string, ReviewJob[]>>({});
  let panelMemberErrors = $state<Record<string, string>>({});
  let loadingMembers = $state<Record<string, boolean>>({});
  let interestedPanelRun: string | undefined = undefined;

  // Roborev streams newline-delimited JSON, not server-sent events.
  let eventStreamConnected = $state(false);
  let activeEventOwner: string | undefined;

  function buildQuery(): ListJobsQuery {
    const q: ListJobsQuery = {
      limit: loadedLimit,
      omit_prompt: "true",
      include_findings: "true",
      sort: sortColumn,
      direction: sortDirection,
    };
    if (filterRepo) q.repo = [filterRepo];
    if (filterBranch === "(none)") q.branch_empty = "true";
    else if (filterBranch) q.branch = filterBranch;
    if (filterStatus) q.status = filterStatus;
    if (filterSearch.value) q.search = filterSearch.value;
    if (booleanFilterPreferences.hideClosed) q.closed = "false";
    if (filterJobType) q.job_type = filterJobType;
    if (!booleanFilterPreferences.showAutoDesign) q.hide_classify_jobs = "true";
    return q;
  }

  function filterScope(): string {
    const query = buildQuery();
    delete query.limit;
    return JSON.stringify(query);
  }

  function queryHasActiveFilters(query: ListJobsQuery): boolean {
    return Boolean(
      query.repo ||
      query.branch ||
      query.branch_empty ||
      query.status ||
      query.search ||
      query.closed ||
      query.job_type ||
      query.hide_classify_jobs,
    );
  }

  function hasActiveFilters(): boolean {
    return queryHasActiveFilters(buildQuery());
  }

  function statusCountsFromStats(s: JobStats): JobStatusCounts {
    return {
      queued: s.queued ?? 0,
      running: s.running ?? 0,
      done: s.done,
      failed: s.failed ?? 0,
    };
  }

  function getPanelParentForMemberId(memberId: number): ReviewJob | undefined {
    for (const [run, members] of Object.entries(panelMembers)) {
      if (members.some((member) => member.id === memberId))
        return listedJobs().find(
          (job) => job.panel_run_uuid === run && isPanelParent(job),
        );
    }
    return undefined;
  }

  function wantsPanelMembers(runUuid: string): boolean {
    return expandedPanels[runUuid] === true || interestedPanelRun === runUuid;
  }

  async function fetchJobsAuthority(
    query: ListJobsQuery,
    retain: number[] | undefined,
    signal: AbortSignal,
  ): Promise<JobsAuthority> {
    const filtered = queryHasActiveFilters(query);
    const countScope = JSON.stringify(query);
    const request = retain ? { ...query, retain_id: retain } : query;
    let result;
    try {
      result = await retryIdempotentRead(
        (attemptSignal) =>
          executeRoborevRequest(
            "list Roborev jobs",
            (requestSignal) =>
              api.listJobs(
                filtered ? request : { ...request, omit_stats: "true" },
                { signal: requestSignal },
              ),
            attemptSignal,
          ),
        signal,
      );
    } catch (cause) {
      if (cause instanceof RoborevHTTPError) {
        throw new RoborevResponseError(
          "list Roborev jobs",
          "Failed to load jobs",
          cause,
        );
      }
      throw cause;
    }
    const nextStats = result.stats ?? emptyStats;
    const exactStats = result.filtered_stats ?? nextStats;
    return {
      jobs: result.jobs ?? [],
      retained: result.retained_jobs ?? [],
      hasMore: result.has_more ?? false,
      nextCursor: result.next_cursor ?? undefined,
      stats: nextStats,
      filteredStatusCounts: filtered
        ? statusCountsFromStats(exactStats)
        : undefined,
      countScope,
      queryScope: JSON.stringify(query),
    };
  }

  function publishJobsAuthority(
    authority: JobsAuthority,
    generation: number,
  ): string[] {
    if (generation !== jobsAuthorityGeneration) return [];
    if (JSON.stringify(buildQuery()) !== authority.queryScope) return [];
    publishedJobsRevision += 1;
    publishedJobsAuthority = authority;
    pageScope = filterScope();
    sortPending = false;
    sortError = null;
    storeError = null;
    jobs = [...authority.jobs];
    retained = retainedRows(authority.retained);
    hasMore = authority.hasMore && jobs.length < maxLoadedJobs;
    allResultsLoaded = !authority.hasMore;
    nextCursor = authority.nextCursor;
    stats = authority.stats;
    if (authority.filteredStatusCounts !== undefined) {
      filteredStatusCounts = authority.filteredStatusCounts;
      filteredStatusCountsScope = authority.countScope;
    }
    const runs = new Set<string>();
    for (const job of gridJobs) {
      const runUuid = job.panel_run_uuid;
      if (runUuid && wantsPanelMembers(runUuid)) runs.add(runUuid);
    }
    if (interestedPanelRun) runs.add(interestedPanelRun);
    for (const runUuid of Object.keys(panelMembers)) {
      if (!runs.has(runUuid)) delete panelMembers[runUuid];
    }
    adjustHiddenHighlight();
    return Array.from(runs);
  }

  // A failed request reports its error only while no newer request has
  // started. A newer request owns the rows, and its result replaces them.
  // The newest request also decides a pending sort, whoever started it: a
  // sort reload's own response is discarded once a newer request starts.
  async function refreshJobsAuthority(
    query: ListJobsQuery,
    signal: AbortSignal,
    reportFailure = false,
  ): Promise<JobsAuthority> {
    const generation = ++jobsAuthorityGeneration;
    let requested = gridRetention();
    const read = async () => {
      try {
        return await fetchJobsAuthority(query, requested, signal);
      } catch (failure) {
        if (
          !signal.aborted &&
          !isAbortError(failure) &&
          generation === jobsAuthorityGeneration
        ) {
          const error = describeFailure(
            failure instanceof RoborevResponseError ? failure.cause : failure,
          );
          if (error.code === 401 || error.code === 403) {
            jobs = [];
            retained = [];
            panelMembers = {};
            gridOpener = undefined;
            highlightedJobId = undefined;
            publishedJobsAuthority = undefined;
            filteredStatusCounts = undefined;
            stats = emptyStats;
            hasMore = false;
            allResultsLoaded = true;
            nextCursor = undefined;
            storeError = error;
            sortPending = false;
          } else if (sortPending) {
            sortPending = false;
            sortError =
              failure instanceof Error ? failure.message : String(failure);
          } else if (
            reportFailure ||
            readGridAnchor ||
            (jobs.length === 0 && pageScope !== filterScope())
          ) {
            storeError = error;
          }
        }
        throw failure;
      }
    };
    // A user can move while the request is in flight. Only recheck an
    // off-page control whose membership the daemon hasn't already decided.
    let authority = await read();
    let retried = false;
    while (authority.hasMore && generation === jobsAuthorityGeneration) {
      const current = gridRetention();
      if (
        !current?.some(
          (id) =>
            !requested?.includes(id) &&
            !authority.jobs.some((job) => job.id === id),
        )
      )
        break;
      if (retried) {
        // Don't chase a moving target or replace a still-focused tile.
        storeError = {
          unreachable: false,
          message: "Grid position changed during refresh",
        };
        return authority;
      }
      retried = true;
      requested = current;
      authority = await read();
    }
    const expandedRuns = publishJobsAuthority(authority, generation);
    for (const runUuid of expandedRuns) fetchPanelMembers(runUuid);
    return authority;
  }

  function startLoading(): number {
    loadingRequest += 1;
    loading = true;
    return loadingRequest;
  }

  function finishLoading(request: number): void {
    if (request === loadingRequest) loading = false;
  }

  async function loadJobsRequest(
    requestOwner = owner,
    reportFailure = true,
  ): Promise<JobsAuthority> {
    const query = buildQuery();
    let request = 0;
    return await workflow.jobs(requestOwner, async (signal) => {
      request = startLoading();
      if (!readGridAnchor || !jobs.length) storeError = null;
      loadMoreError = null;
      const countScope = JSON.stringify(query);
      if (hasActiveFilters() && filteredStatusCountsScope !== countScope) {
        filteredStatusCounts = undefined;
      }
      try {
        return await refreshJobsAuthority(query, signal, reportFailure);
      } finally {
        finishLoading(request);
      }
    });
  }

  function loadJobs(): Promise<void> {
    return loadJobsRequest().then(
      () => undefined,
      () => undefined,
    );
  }

  async function loadMore(): Promise<void> {
    if (!hasMore || loading || jobs.length === 0) return;
    const scope = filterScope();
    if (pageScope !== scope || nextCursor === undefined) return;
    const remaining = maxLoadedJobs - jobs.length;
    const query = buildQuery();
    query.limit = Math.min(pageSize, remaining);
    query.cursor = nextCursor;
    query.omit_stats = "true";
    // Live updates reload the list under their own owner, so they never
    // cancel this request. A page fetched for a list that a newer load has
    // since replaced would skip the rows between the two, so its result
    // and its error are dropped. A reload that started before this request
    // can still publish during it, so both counters are checked.
    const generation = jobsAuthorityGeneration;
    const revision = publishedJobsRevision;
    const pageStillApplies = () =>
      generation === jobsAuthorityGeneration &&
      revision === publishedJobsRevision;
    let request = 0;
    try {
      await workflow.jobs(owner, async (signal) => {
        request = startLoading();
        loadMoreError = null;
        try {
          let result;
          try {
            result = await retryIdempotentRead(
              (attemptSignal) =>
                executeRoborevRequest(
                  "load more Roborev jobs",
                  (requestSignal) =>
                    api.listJobs(query, { signal: requestSignal }),
                  attemptSignal,
                ),
              signal,
            );
          } catch (cause) {
            if (cause instanceof RoborevHTTPError) {
              throw new RoborevResponseError(
                "load more Roborev jobs",
                "Failed to load more jobs",
                cause,
              );
            }
            throw cause;
          }
          if (signal.aborted || pageScope !== scope || !pageStillApplies()) {
            return;
          }
          const existingIds = new Set(jobs.map((job) => job.id));
          const fresh = (result.jobs ?? [])
            .filter((job) => !existingIds.has(job.id))
            .slice(0, remaining);
          jobs = [...jobs, ...fresh];
          // A refresh can evict the reviewers while the panel stays expanded.
          for (const job of fresh) {
            const run = job.panel_run_uuid;
            if (run && isPanelParent(job) && isPanelExpanded(run))
              ensurePanelMembers(run);
          }
          if (retained.length) {
            retained = result.has_more
              ? retained.filter(
                  (old) => !fresh.some((job) => job.id === old.id),
                )
              : [];
            adjustHiddenHighlight();
          }
          hasMore = (result.has_more ?? false) && jobs.length < maxLoadedJobs;
          allResultsLoaded = !(result.has_more ?? false);
          nextCursor = result.next_cursor ?? undefined;
          loadedLimit = Math.max(pageSize, jobs.length);
        } catch (failure) {
          if (signal.aborted || isAbortError(failure) || !pageStillApplies()) {
            return;
          }
          loadMoreError =
            failure instanceof Error ? failure.message : String(failure);
        } finally {
          finishLoading(request);
        }
      });
    } catch {
      // Errors and aborts are handled inside the request callback.
    }
  }

  // Filter actions
  function submitSearch(value: string): CancelableSearch {
    applyFilter("search", value || undefined);
    let aborted = false;
    const promise = loadJobsRequest().then(
      (authority) => {
        if (
          !aborted &&
          value.trim() &&
          authority === publishedJobsAuthority &&
          authority.jobs.length === 0
        ) {
          reportCoreAction("search_empty");
        }
      },
      () => undefined,
    );
    return {
      abort: () => {
        aborted = true;
        workflow.stopJobs(owner);
      },
      promise,
    };
  }

  function setFilter(key: StringFilterKey, value: string | undefined): void;
  function setFilter(key: BooleanFilterKey, value: boolean): void;
  function setFilter(
    key: FilterKey,
    value: string | boolean | undefined,
  ): void {
    applyFilter(key, value);
    void loadJobs();
  }

  function applyFilter(
    key: FilterKey,
    value: string | boolean | undefined,
  ): void {
    const previousScope = filterScope();
    switch (key) {
      case "repo":
        if (typeof value === "boolean") return;
        filterRepo = value;
        break;
      case "branch":
        if (typeof value === "boolean") return;
        filterBranch = value;
        break;
      case "status":
        if (typeof value === "boolean") return;
        filterStatus = value;
        break;
      case "search":
        if (typeof value === "boolean") return;
        filterSearch = { value };
        break;
      case "hideClosed":
        if (typeof value !== "boolean") return;
        setBooleanFilterPreference(key, value, filterOwner);
        break;
      case "jobType":
        if (typeof value === "boolean") return;
        filterJobType = value;
        break;
      case "showAutoDesign":
        if (typeof value !== "boolean") return;
        setBooleanFilterPreference(key, value, filterOwner);
        break;
    }
    if (filterScope() !== previousScope) loadedLimit = pageSize;
  }

  function clearFilters(): void {
    const previousScope = filterScope();
    filterRepo = undefined;
    filterBranch = undefined;
    filterStatus = undefined;
    filterSearch = {};
    filterJobType = undefined;
    if (filterScope() !== previousScope) loadedLimit = pageSize;
    void loadJobs();
  }

  function setRepoBranchFilter(
    repo: string | undefined,
    branch: string | undefined,
  ): void {
    const previousScope = filterScope();
    filterRepo = repo;
    filterBranch = branch;
    if (filterScope() !== previousScope) loadedLimit = pageSize;
    void loadJobs();
  }

  function setSortColumn(col: SortColumn): void {
    if (sortColumn === col) {
      sortDirection = sortDirection === "asc" ? "desc" : "asc";
    } else {
      sortColumn = col;
      sortDirection = DESCENDING_FIRST.has(col) ? "desc" : "asc";
    }
    loadedLimit = pageSize;
    reloadSortedJobs();
  }

  function reloadSortedJobs(): void {
    sortPending = true;
    sortError = null;
    void loadJobs();
  }

  // Job actions
  async function fetchJobAuthority(
    id: number,
    signal: AbortSignal,
  ): Promise<ReviewJob | undefined> {
    try {
      const result = await executeRoborevRequest(
        "load authoritative Roborev job",
        (requestSignal) =>
          api.listJobs(
            {
              id,
              limit: 1,
              omit_prompt: "true",
            } satisfies ListJobsQuery,
            { signal: requestSignal },
          ),
        signal,
      );
      return result.jobs?.[0];
    } catch (cause) {
      if (cause instanceof RoborevHTTPError) {
        throw new RoborevResponseError(
          "load authoritative Roborev job",
          "Failed to revalidate job",
          cause,
        );
      }
      throw cause;
    }
  }

  // The page reload builds its query when reconciliation starts. A query built
  // before the mutation would miss a sort or filter the user changed while it
  // ran, and its newer generation would discard that change's reload. The
  // reload holds the loading state, so a page of older jobs waits for it: a
  // page appended first would change the list size the reload was built for,
  // and publishing would discard the reload's rows.
  async function reconcileJobMutation<A>(
    id: number,
    acknowledged:
      | { readonly acknowledged: true; readonly value: A }
      | { readonly acknowledged: false },
    observedValue: A,
    isApplied: (job: ReviewJob) => boolean,
    signal: AbortSignal,
  ): Promise<
    { readonly found: true; readonly value: A } | { readonly found: false }
  > {
    // A failed lookup must not interrupt the page reload: the reload has
    // replaced any pending sort reload, and only its outcome settles
    // that sort. The lookup failure is reported once both finish.
    const { controller, unlink } = linkAbortController(signal);
    const targetPromise = fetchJobAuthority(id, controller.signal).then(
      (value) => ({ ok: true as const, value }),
      (error: unknown) => ({ ok: false as const, error }),
    );
    const pagePromise = (async () => {
      const request = startLoading();
      try {
        await refreshJobsAuthority(buildQuery(), signal);
      } finally {
        finishLoading(request);
      }
    })();

    const [target] = await Promise.all([targetPromise, pagePromise]).finally(
      () => {
        unlink();
        controller.abort();
      },
    );
    if (!target.ok) throw target.error;
    if (target.value !== undefined && isApplied(target.value)) {
      return {
        found: true,
        value: acknowledged.acknowledged ? acknowledged.value : observedValue,
      };
    }
    return { found: false };
  }

  function cancelJob(id: number): Promise<void> {
    const observedValue = { success: true } satisfies CancelJobResponse;
    return workflow
      .mutate({
        key: `job:${id}`,
        operation: "cancel Roborev job",
        mutation: async (signal) => {
          try {
            return await executeRoborevRequest(
              "cancel Roborev job",
              (requestSignal) =>
                api.cancelJob({ job_id: id }, { signal: requestSignal }),
              signal,
            );
          } catch (cause) {
            if (cause instanceof RoborevHTTPError) {
              throw new RoborevMutationError("cancel Roborev job", cause);
            }
            throw cause;
          }
        },
        reconcile: (acknowledged, signal) =>
          reconcileJobMutation(
            id,
            acknowledged,
            observedValue,
            (job) => job.status === "canceled",
            signal,
          ),
        onAcknowledgedRefreshFailure: () =>
          opts.onError?.(
            "Job was canceled, but the refreshed job list is unavailable",
          ),
      })
      .then(
        () => {
          if (selectedJobId === id) selectedReviewRevision += 1;
        },
        (failure: unknown) => {
          if (isAbortError(failure)) return;
          opts.onError?.(
            roborevMutationFailureMessage("Failed to cancel job", failure),
          );
        },
      );
  }

  function rerunJob(id: number, agent?: string): Promise<void> {
    if (rerunningJobIds.has(id)) return Promise.resolve();
    rerunningJobIds = new Set(rerunningJobIds).add(id);
    const requestID = globalThis.crypto.randomUUID();
    const submit = async (signal: AbortSignal) => {
      try {
        return await executeRoborevRequest(
          "rerun Roborev job",
          (requestSignal) =>
            api.rerunJob(
              { job_id: id, request_id: requestID, ...(agent && { agent }) },
              { signal: requestSignal },
            ),
          signal,
        );
      } catch (cause) {
        if (cause instanceof RoborevHTTPError) {
          throw new RoborevMutationError("rerun Roborev job", cause);
        }
        throw cause;
      }
    };

    return workflow
      .mutate({
        key: `job:${id}`,
        operation: "rerun Roborev job",
        mutation: submit,
        reconcile: async (acknowledged, signal) => {
          const result = acknowledged.acknowledged
            ? acknowledged.value
            : await submit(signal);
          return await reconcileJobMutation(
            result.job_id,
            { acknowledged: true, value: result },
            result,
            () => true,
            signal,
          );
        },
        onAcknowledgedRefreshFailure: () =>
          opts.onError?.(
            "Job was rerun, but the refreshed job list is unavailable",
          ),
      })
      .then(
        (response) => {
          if (selectedJobId === id) selectedReviewRevision += 1;
          if (response.job_id !== id) opts.navigate(response.job_id);
        },
        (failure: unknown) => {
          if (isAbortError(failure)) return;
          opts.onError?.(
            roborevMutationFailureMessage("Failed to rerun job", failure),
          );
        },
      )
      .finally(() => {
        const next = new Set(rerunningJobIds);
        next.delete(id);
        rerunningJobIds = next;
      });
  }

  function fetchPanelMembers(runUuid: string): void {
    workflow.panel(owner, runUuid, {
      onStart: () => {
        loadingMembers = { ...loadingMembers, [runUuid]: true };
        const startedErrors = { ...panelMemberErrors };
        delete startedErrors[runUuid];
        panelMemberErrors = startedErrors;
      },
      read: async (signal) => {
        let result;
        try {
          result = await retryIdempotentRead(
            (attemptSignal) =>
              executeRoborevRequest(
                "load Roborev panel members",
                (requestSignal) =>
                  api.listJobs(
                    {
                      panel_run: runUuid,
                      limit: 0,
                      omit_prompt: "true",
                      omit_stats: "true",
                      include_findings: "true",
                    },
                    { signal: requestSignal },
                  ),
                attemptSignal,
              ),
            signal,
          );
        } catch (cause) {
          if (cause instanceof RoborevHTTPError) {
            throw new RoborevResponseError(
              "load Roborev panel members",
              "Failed to load panel members",
              cause,
            );
          }
          throw cause;
        }
        return (result.jobs ?? [])
          .filter((job) => job.panel_role === "member")
          .sort(
            (a, b) => (a.panel_member_index ?? 0) - (b.panel_member_index ?? 0),
          );
      },
      onSuccess: (members) => {
        panelMembers = { ...panelMembers, [runUuid]: members };
        const memberErrors = { ...panelMemberErrors };
        delete memberErrors[runUuid];
        panelMemberErrors = memberErrors;
        adjustHiddenHighlight(runUuid);
      },
      onFailure: (failure) => {
        const message =
          failure instanceof Error ? failure.message : String(failure);
        panelMemberErrors = { ...panelMemberErrors, [runUuid]: message };
        if (!readGridAnchor || !isPanelExpanded(runUuid))
          opts.onError?.(message);
      },
      onSettled: () => {
        loadingMembers = { ...loadingMembers, [runUuid]: false };
      },
    });
  }

  function togglePanel(job: ReviewJob): void {
    if (!isPanelParent(job)) return;
    const runUuid = job.panel_run_uuid;
    if (!runUuid) return;
    const open = expandedPanels[runUuid] === true;
    if (open && highlightedJobId !== undefined) {
      const highlightedMember =
        panelMembers[runUuid]?.some(
          (member) => member.id === highlightedJobId,
        ) ?? false;
      if (highlightedMember) highlightedJobId = job.id;
    }
    expandedPanels = { ...expandedPanels, [runUuid]: !open };
    if (!open) ensurePanelMembers(runUuid);
  }

  function ensurePanelMembers(runUuid: string): void {
    if (
      panelMembers[runUuid] === undefined &&
      loadingMembers[runUuid] !== true
    ) {
      fetchPanelMembers(runUuid);
    }
  }

  function setPanelMemberInterest(runUuid: string | undefined): void {
    interestedPanelRun = runUuid;
    if (runUuid !== undefined) fetchPanelMembers(runUuid);
  }

  function refreshPanelMembers(runUuid: string): void {
    fetchPanelMembers(runUuid);
  }

  function adjustHiddenHighlight(runUuid?: string): void {
    if (highlightedJobId === undefined) return;
    if (getVisibleJobs().some((job) => job.id === highlightedJobId)) return;
    const parent =
      runUuid !== undefined
        ? listedJobs().find(
            (job) => isPanelParent(job) && job.panel_run_uuid === runUuid,
          )
        : getPanelParentForMemberId(highlightedJobId);
    highlightedJobId = parent?.id;
  }

  const isPanelExpanded = (runUuid: string) => expandedPanels[runUuid] === true;

  // Selection — setSelectedJobId sets state only (no
  // navigation), used by the route-sync effect to avoid
  // an infinite effect_update_depth_exceeded cycle.
  function setSelectedJobId(id: number | undefined): void {
    selectedJobId = id;
    if (gridOpener?.id === id) return;
    if (!readGridAnchor) retained = [];
    if (id === undefined) gridOpener = undefined;
    else gridOpener = { id, parent: getPanelParentForMemberId(id)?.id };
  }

  function selectJob(id: number): void {
    setSelectedJobId(id);
    highlightedJobId = id;
    opts.navigate(id);
  }

  function deselectJob(): void {
    setSelectedJobId(undefined);
    opts.navigate();
  }

  function connectEventStream(baseUrl: string): string {
    const eventOwner = makeRoborevOwner(`${owner}:events`);
    const liveReconcileOwner = `${eventOwner}:reconcile`;
    activeEventOwner = eventOwner;
    eventStreamConnected = false;

    // Stream reconciliation has independent latest-request ownership. UI
    // filtering, pagination, and refreshes intentionally cancel one another,
    // but must never interrupt the stream callback that keeps live state in
    // sync.
    const reconcile = async (
      reconcileOwner: string,
      signal: AbortSignal,
    ): Promise<void> => {
      const onAbort = () => workflow.stopJobs(reconcileOwner);
      signal.addEventListener("abort", onAbort, { once: true });
      try {
        await loadJobsRequest(reconcileOwner, false);
      } catch (cause) {
        if (signal.aborted || isAbortError(cause)) throw cause;
        throw new RoborevStreamError(
          "reconcile Roborev jobs from live events",
          {
            retryable: true,
            cause,
          },
        );
      } finally {
        signal.removeEventListener("abort", onAbort);
      }
    };

    workflow.connectEvents({
      owner: eventOwner,
      baseUrl,
      onInitialOpen: (signal) => reconcile(eventOwner, signal),
      onOpen: () => {
        if (activeEventOwner !== eventOwner) return;
        eventStreamConnected = true;
      },
      onEvent: (event) => {
        if (
          activeEventOwner === eventOwner &&
          selectedJobId !== undefined &&
          (selectedJobId === event.job_id ||
            event.type === "review.updated" ||
            event.type === "review.commented")
        ) {
          selectedReviewRevision += 1;
        }
      },
      onEventReconcile: (signal) => reconcile(liveReconcileOwner, signal),
      onReconnect: (_checkpoint, signal) => {
        if (activeEventOwner === eventOwner && selectedJobId !== undefined) {
          // The connection may have missed any job or review-state event
          // while it was down, so revalidate the selected authority once
          // before resuming the stream.
          selectedReviewRevision += 1;
        }
        return reconcile(eventOwner, signal);
      },
      onError: () => {
        if (activeEventOwner !== eventOwner) return;
        eventStreamConnected = false;
      },
    });
    return eventOwner;
  }

  function disconnectEventStream(eventOwner: string): void {
    workflow.stop(eventOwner);
    workflow.stop(`${eventOwner}:reconcile`);
    if (activeEventOwner !== eventOwner) return;
    activeEventOwner = undefined;
    eventStreamConnected = false;
  }

  // Selection helpers for keyboard nav
  function selectNextJob(): void {
    const visibleJobs = getVisibleJobs();
    if (visibleJobs.length === 0) return;
    if (selectedJobId === undefined) {
      selectJob(visibleJobs[0]!.id);
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === selectedJobId);
    if (idx < visibleJobs.length - 1) selectJob(visibleJobs[idx + 1]!.id);
  }

  function selectPrevJob(): void {
    const visibleJobs = getVisibleJobs();
    if (visibleJobs.length === 0) return;
    if (selectedJobId === undefined) {
      selectJob(visibleJobs[visibleJobs.length - 1]!.id);
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === selectedJobId);
    if (idx > 0) selectJob(visibleJobs[idx - 1]!.id);
  }

  function getVisibleJobs(): ReviewJob[] {
    return withPanelMembers(listedJobs());
  }

  function withPanelMembers(rows: ReviewJob[]): ReviewJob[] {
    const visible: ReviewJob[] = [];
    for (const job of rows) {
      visible.push(job);
      const runUuid = job.panel_run_uuid;
      if (
        runUuid &&
        expandedPanels[runUuid] === true &&
        panelMembers[runUuid] !== undefined
      ) {
        visible.push(...(panelMembers[runUuid] ?? []));
      }
    }
    return visible;
  }

  const gridGroups = $derived(
    Map.groupBy(withPanelMembers(gridJobs), (job) => job.repo_id),
  );

  // Highlight navigation (j/k without opening drawer)
  function highlightJob(id: number): void {
    highlightedJobId = id;
  }

  function highlightNextJob(visibleJobs: JobOrder = getVisibleJobs()): void {
    if (visibleJobs.length === 0) return;
    if (highlightedJobId === undefined) {
      highlightedJobId = visibleJobs[0]!.id;
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === highlightedJobId);
    if (idx < visibleJobs.length - 1) {
      highlightedJobId = visibleJobs[idx + 1]!.id;
    }
  }

  function highlightPrevJob(visibleJobs: JobOrder = getVisibleJobs()): void {
    if (visibleJobs.length === 0) return;
    if (highlightedJobId === undefined) {
      highlightedJobId = visibleJobs[visibleJobs.length - 1]!.id;
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === highlightedJobId);
    if (idx > 0) highlightedJobId = visibleJobs[idx - 1]!.id;
  }

  function hasLoadedJobs(): boolean {
    return publishedJobsAuthority !== undefined;
  }

  // A scope with no reviews at all, which the first-review page replaces the
  // list for. A list emptied by a chosen filter, or by hiding closed reviews
  // that exist, keeps the filter message instead.
  function isFirstReviewEligible(): boolean {
    return (
      hasLoadedJobs() &&
      storeError === null &&
      jobs.length === 0 &&
      !filterRepo &&
      !filterBranch &&
      !filterStatus &&
      !filterSearch.value &&
      !filterJobType &&
      !(
        booleanFilterPreferences.hideClosed &&
        stats.closed + stats.failed + stats.canceled > 0
      )
    );
  }

  function dispose(): void {
    if (disposed) return;
    disposed = true;
    booleanFilterSubscribers.delete(filterOwner);
    if (activeEventOwner !== undefined) {
      disconnectEventStream(activeEventOwner);
    }
    if (ownsWorkflow) workflow.dispose();
    else workflow.stop(owner);
  }

  booleanFilterSubscribers.set(filterOwner, () => {
    if (!disposed) {
      loadedLimit = pageSize;
      void loadJobs();
    }
  });

  return {
    getJobs: () => jobs,
    getVisibleJobs,
    getGridGroups: () => gridGroups,
    getExpandedPanels: (): Readonly<typeof expandedPanels> => expandedPanels,
    getPageScope: () => pageScope,
    trackGridAnchor,
    getGridOpener: () => gridOpener,
    isLoading: () => loading,
    hasLoadedJobs,
    isFirstReviewEligible,
    getHasMore: () => hasMore,
    getStats: () => stats,
    getFilteredStatusCounts: () => filteredStatusCounts,
    usesFilteredStatusCounts: hasActiveFilters,
    getError: () => storeError,
    getLoadMoreError: () => loadMoreError,
    isSortPending: () => sortPending,
    getSortError: () => sortError,
    getSelectedJobId: () => selectedJobId,
    getSelectedReviewRevision: () => selectedReviewRevision,
    getHighlightedJobId: () => highlightedJobId,
    getFilterRepo: () => filterRepo,
    getFilterBranch: () => filterBranch,
    getFilterStatus: () => filterStatus,
    getFilterSearch: () => filterSearch.value,
    getFilterHideClosed: () => booleanFilterPreferences.hideClosed,
    getFilterJobType: () => filterJobType,
    getFilterShowAutoDesign: () => booleanFilterPreferences.showAutoDesign,
    getSortColumn: () => sortColumn,
    getSortDirection: () => sortDirection,
    areAllJobsLoaded: () => allResultsLoaded,
    isEventStreamConnected: () => eventStreamConnected,
    dispose,
    togglePanel,
    ensurePanelMembers,
    setPanelMemberInterest,
    refreshPanelMembers,
    isPanelExpanded,
    getPanelMembers: (runUuid: string) => panelMembers[runUuid],
    getPanelMemberError: (runUuid: string) => panelMemberErrors[runUuid],
    isLoadingMembers: (runUuid: string) => loadingMembers[runUuid] === true,
    repositoryReviewFailures,
    isRepositoryReviewPending: (rootPath: string) =>
      pendingRepositoryReviews.has(rootPath),
    beginRepositoryReview: (rootPath: string) => {
      if (pendingRepositoryReviews.has(rootPath)) return false;
      pendingRepositoryReviews.add(rootPath);
      return true;
    },
    endRepositoryReview: (rootPath: string) =>
      pendingRepositoryReviews.delete(rootPath),
    loadJobs,
    stopJobs: () => workflow.stopJobs(owner),
    loadMore,
    setFilter,
    submitSearch,
    setRepoBranchFilter,
    clearFilters,
    setSortColumn,
    retrySort: reloadSortedJobs,
    cancelJob,
    rerunJob,
    isRerunning: (id: number) => rerunningJobIds.has(id),
    setSelectedJobId,
    selectJob,
    deselectJob,
    selectNextJob,
    selectPrevJob,
    highlightJob,
    highlightNextJob,
    highlightPrevJob,
    connectEventStream,
    disconnectEventStream,
  };
}

export type JobsStore = ReturnType<typeof createJobsStore>;
