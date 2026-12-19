import { Effect, Option } from "effect";
import { Setting, type SettingCodec } from "@kenn-io/kit-ui";
import { SvelteMap, SvelteSet } from "svelte/reactivity";
import type { AppRuntime } from "../../runtime/runtime";
import {
  executeRoborevRequest,
  type RoborevHTTPError,
  RoborevStreamError,
} from "../../api/client";
import { retryIdempotentRead } from "../../api/retry-policy";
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
  makeRoborevOwner,
  RoborevMutationError,
  roborevMutationFailureMessage,
  RoborevResponseError,
  RoborevWorkflow,
} from "./workflow";
import { type DaemonLoadFailure, describeFailure } from "./daemon.svelte";

type CancelJobResponse = CancelJobOutputBody;
type ListJobsQuery = ListJobsParams;

export interface JobsStoreOptions {
  api?: {
    readonly cancelJob: typeof cancelJobRequest;
    readonly listJobs: typeof listJobs;
    readonly rerunJob: typeof rerunJobRequest;
  };
  runtime: AppRuntime;
  owner: string;
  navigate: (jobId?: number) => void;
  onError?: (msg: string) => void;
}

export interface JobStatusCounts {
  queued: number;
  running: number;
  done: number;
  failed: number;
}

interface JobsAuthority {
  readonly jobs: ReadonlyArray<ReviewJob>;
  readonly hasMore: boolean;
  readonly nextCursor: string | undefined;
  readonly stats: JobStats;
  readonly filteredStatusCounts: Option.Option<JobStatusCounts>;
  readonly countScope: string;
  readonly queryScope: string;
  readonly anchor?: ReviewJob;
  readonly anchorFailure?: { job: ReviewJob; error: DaemonLoadFailure };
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
const DEFAULT_PAGE_LIMIT = 50;
// Numeric and time columns open largest or newest first.
const DESCENDING_FIRST = new Set<SortColumn>([
  "id",
  "elapsed",
  "cost",
  "findings",
  "enqueued_at",
]);
const MAX_LOADED_JOBS = 10_000;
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
  const api = opts.api ?? {
    cancelJob: cancelJobRequest,
    listJobs,
    rerunJob: rerunJobRequest,
  };
  const filterOwner = Symbol(opts.owner);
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
  let stats = $state<JobStats>({
    queued: 0,
    running: 0,
    done: 0,
    failed: 0,
    canceled: 0,
    skipped: 0,
    closed: 0,
    open: 0,
  });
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
  let loadedLimit = DEFAULT_PAGE_LIMIT;
  // Keep at most one displaced tile outside the cursor-backed prefix.
  // A normal page takes its place when it reaches the same job.
  let gridAnchor = $state<ReviewJob>();
  const listedJobs = $derived(gridAnchor ? [...jobs, gridAnchor] : jobs);
  let readGridAnchor: (() => number | undefined) | undefined;

  function trackGridAnchor(read: () => number | undefined) {
    readGridAnchor = read;
    return () => {
      if (readGridAnchor !== read) return;
      readGridAnchor = undefined;
      if (gridAnchor) {
        gridAnchor = undefined;
        adjustHiddenHighlight();
      }
    };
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

  function statusCountsFromStats(stats: JobStats): JobStatusCounts {
    return {
      queued: stats.queued ?? 0,
      running: stats.running ?? 0,
      done: stats.done,
      failed: stats.failed ?? 0,
    };
  }

  function getPanelParentForMemberId(memberId: number): ReviewJob | undefined {
    for (const job of listedJobs) {
      const runUuid = job.panel_run_uuid;
      if (!runUuid || !isPanelParent(job)) continue;
      if (panelMembers[runUuid]?.some((member) => member.id === memberId)) {
        return job;
      }
    }
    return undefined;
  }

  function wantsPanelMembers(runUuid: string): boolean {
    return expandedPanels[runUuid] === true || interestedPanelRun === runUuid;
  }

  const fetchJobsAuthority = Effect.fn("RoborevJobs.fetchAuthority")(function* (
    query: ListJobsQuery,
  ) {
    const filtered = queryHasActiveFilters(query);
    const countScope = JSON.stringify(query);
    const result = yield* executeRoborevRequest("list Roborev jobs", (signal) =>
      api.listJobs(filtered ? query : { ...query, omit_stats: "true" }, {
        signal,
      }),
    ).pipe(
      retryIdempotentRead,
      Effect.catchTag("RoborevHTTPError", (cause) =>
        Effect.fail(
          RoborevResponseError.make({
            operation: "list Roborev jobs",
            message: "Failed to load jobs",
            cause,
          }),
        ),
      ),
    );
    const stats = result.stats ?? {
      queued: 0,
      running: 0,
      done: 0,
      failed: 0,
      canceled: 0,
      skipped: 0,
      closed: 0,
      open: 0,
    };
    const exactStats = result.filtered_stats ?? stats;
    return {
      jobs: result.jobs ?? [],
      hasMore: result.has_more ?? false,
      nextCursor: result.next_cursor ?? undefined,
      stats,
      filteredStatusCounts: filtered
        ? Option.some(statusCountsFromStats(exactStats))
        : Option.none(),
      countScope,
      queryScope: JSON.stringify(query),
    } satisfies JobsAuthority;
  });

  const publishJobsAuthority = (authority: JobsAuthority, generation: number) =>
    Effect.sync(() => {
      if (generation !== jobsAuthorityGeneration) return [];
      if (JSON.stringify(buildQuery()) !== authority.queryScope) return [];
      publishedJobsRevision += 1;
      publishedJobsAuthority = authority;
      pageScope = filterScope();
      sortPending = false;
      sortError = null;
      jobs = [...authority.jobs];
      gridAnchor = readGridAnchor ? authority.anchor : undefined;
      if (readGridAnchor && authority.anchorFailure)
        storeError = authority.anchorFailure.error;
      hasMore = authority.hasMore && jobs.length < MAX_LOADED_JOBS;
      allResultsLoaded = !authority.hasMore;
      nextCursor = authority.nextCursor;
      stats = authority.stats;
      if (Option.isSome(authority.filteredStatusCounts)) {
        filteredStatusCounts = authority.filteredStatusCounts.value;
        filteredStatusCountsScope = authority.countScope;
      }
      const runs = new Set<string>();
      for (const job of listedJobs) {
        const runUuid = job.panel_run_uuid;
        if (runUuid && wantsPanelMembers(runUuid)) runs.add(runUuid);
      }
      if (interestedPanelRun) runs.add(interestedPanelRun);
      for (const runUuid of Object.keys(panelMembers)) {
        if (!runs.has(runUuid)) delete panelMembers[runUuid];
      }
      adjustHiddenHighlight();
      return Array.from(runs);
    });

  // The by-ID endpoint ignores list filters. The old job already matched
  // this scope, so check mutable state and preserve its search identity.
  function stillMatches(query: ListJobsQuery, old: ReviewJob, job: ReviewJob) {
    if (job.id !== old.id || job.repo_id !== old.repo_id) return false;
    if (query.status && job.status !== query.status) return false;
    if (
      query.closed === "false" &&
      (job.closed ||
        (!query.status &&
          ["failed", "canceled", "skipped"].includes(job.status)))
    )
      return false;
    if (
      query.hide_classify_jobs &&
      job.source === "auto_design" &&
      (job.job_type === "classify" || job.status === "skipped")
    )
      return false;
    if (query.job_type && job.job_type !== query.job_type) return false;
    if (query.repo && old.repo_path !== job.repo_path) return false;
    if (
      (query.search || query.branch || query.branch_empty) &&
      old.branch !== job.branch
    )
      return false;
    return !query.search || old.git_ref === job.git_ref;
  }

  // A refresh can displace the visible tile by many pages. Revalidate
  // only that job, without advancing the cursor or growing loadedLimit.
  const fetchAnchoredJobs = (query: ListJobsQuery, generation: number) =>
    Effect.gen(function* () {
      const first = yield* fetchJobsAuthority(query);
      if (
        generation !== jobsAuthorityGeneration ||
        pageScope !== filterScope() ||
        !first.hasMore ||
        first.jobs.length >= MAX_LOADED_JOBS
      )
        return first;
      if (!readGridAnchor) return first;
      const id = readGridAnchor();
      const visible =
        id === undefined
          ? undefined
          : (listedJobs.find((job) => job.id === id) ??
            getPanelParentForMemberId(id));
      // Retry a failed lookup unless another visible tile needs the slot.
      // The failed tile itself is no longer in the DOM.
      const old =
        visible && !first.jobs.some((job) => job.id === visible.id)
          ? visible
          : publishedJobsAuthority?.anchorFailure?.job;
      if (!old || first.jobs.some((job) => job.id === old.id)) return first;
      return yield* fetchJobAuthority(old.id).pipe(
        Effect.match({
          onSuccess: (job) =>
            job && stillMatches(query, old, job)
              ? { ...first, anchor: job }
              : first,
          onFailure: (failure) => ({
            ...first,
            anchorFailure: {
              job: old,
              error: describeFailure(
                failure._tag === "RoborevResponseError"
                  ? (failure.cause as RoborevHTTPError)
                  : failure,
              ),
            },
          }),
        }),
      );
    });

  // A failed request reports its error only while no newer request has
  // started. A newer request owns the rows, and its result replaces them.
  // The newest request also decides a pending sort, whoever started it: a
  // sort reload's own response is discarded once a newer request starts.
  const refreshJobsAuthority = (query: ListJobsQuery, reportFailure = false) =>
    Effect.gen(function* () {
      const generation = yield* Effect.sync(() => {
        jobsAuthorityGeneration += 1;
        return jobsAuthorityGeneration;
      });
      const authority = yield* fetchAnchoredJobs(query, generation).pipe(
        Effect.tapError((failure) =>
          Effect.sync(() => {
            if (generation !== jobsAuthorityGeneration) return;
            if (sortPending) {
              sortPending = false;
              sortError =
                failure instanceof Error ? failure.message : String(failure);
            } else if (
              reportFailure ||
              (jobs.length === 0 && pageScope !== filterScope())
            ) {
              // A silent live reload over an empty table still reports when
              // the current filters and sort never loaded, so it cannot pass
              // a failed load off as no jobs.
              storeError = describeFailure(
                failure._tag === "RoborevResponseError"
                  ? (failure.cause as RoborevHTTPError)
                  : failure,
              );
            }
          }),
        ),
      );
      const expandedRuns = yield* publishJobsAuthority(authority, generation);
      yield* Effect.forEach(expandedRuns, fetchPanelMembersEffect, {
        discard: true,
      });
      return authority;
    });

  function startLoading(): number {
    loadingRequest += 1;
    loading = true;
    return loadingRequest;
  }

  function finishLoading(request: number): void {
    if (request === loadingRequest) loading = false;
  }

  const loadJobsRequestEffect = (
    requestOwner = opts.owner,
    reportFailure = true,
  ) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      const query = buildQuery();
      let request = 0;
      return yield* workflow.jobs(
        requestOwner,
        Effect.sync(() => {
          request = startLoading();
          storeError = null;
          loadMoreError = null;
          const countScope = JSON.stringify(query);
          if (hasActiveFilters() && filteredStatusCountsScope !== countScope)
            filteredStatusCounts = undefined;
        }).pipe(
          Effect.andThen(refreshJobsAuthority(query, reportFailure)),
          Effect.ensuring(Effect.sync(() => finishLoading(request))),
        ),
      );
    });

  // The request has already reported its failure, if that failure still
  // applies.
  const loadJobsEffect = (request = loadJobsRequestEffect()) =>
    request.pipe(Effect.ignore);

  function loadJobs(): void {
    opts.runtime.runCommand(loadJobsEffect(), {
      operation: "load Roborev jobs",
      safeContext: { owner: opts.owner },
      onFailure: () => {},
    });
  }

  const loadMoreEffect = () =>
    Effect.gen(function* () {
      if (!hasMore || loading || jobs.length === 0) return;
      const scope = filterScope();
      if (pageScope !== scope) return;
      if (jobs.length >= MAX_LOADED_JOBS) {
        hasMore = false;
        return;
      }
      const workflow = yield* RoborevWorkflow;
      const query = buildQuery();
      query.limit = DEFAULT_PAGE_LIMIT;
      if (nextCursor === undefined) return;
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
      yield* workflow.jobs(
        opts.owner,
        Effect.gen(function* () {
          yield* Effect.sync(() => {
            request = startLoading();
            loadMoreError = null;
          });
          const result = yield* executeRoborevRequest(
            "load more Roborev jobs",
            (signal) => api.listJobs(query, { signal }),
          ).pipe(
            retryIdempotentRead,
            Effect.catchTag("RoborevHTTPError", (cause) =>
              Effect.fail(
                RoborevResponseError.make({
                  operation: "load more Roborev jobs",
                  message: "Failed to load more jobs",
                  cause,
                }),
              ),
            ),
          );
          yield* Effect.sync(() => {
            if (pageScope !== scope) return;
            if (!pageStillApplies()) return;
            const existingIds = new Set(jobs.map((job) => job.id));
            const remaining = MAX_LOADED_JOBS - jobs.length;
            const fresh = (result.jobs ?? [])
              .filter((job) => !existingIds.has(job.id))
              .slice(0, remaining);
            jobs = [...jobs, ...fresh];
            if (
              gridAnchor &&
              (!result.has_more ||
                jobs.length >= MAX_LOADED_JOBS ||
                fresh.some((job) => job.id === gridAnchor?.id))
            ) {
              gridAnchor = undefined;
              adjustHiddenHighlight();
            }
            hasMore =
              (result.has_more ?? false) && jobs.length < MAX_LOADED_JOBS;
            allResultsLoaded = !(result.has_more ?? false);
            nextCursor = result.next_cursor ?? undefined;
            loadedLimit = Math.max(DEFAULT_PAGE_LIMIT, jobs.length);
          });
        }).pipe(
          Effect.catch((failure) =>
            Effect.sync(() => {
              if (!pageStillApplies()) return;
              loadMoreError =
                failure instanceof Error ? failure.message : String(failure);
            }),
          ),
          Effect.ensuring(Effect.sync(() => finishLoading(request))),
        ),
      );
    });

  function loadMore(): void {
    opts.runtime.runCommand(loadMoreEffect(), {
      operation: "load more Roborev jobs",
      safeContext: { owner: opts.owner },
      onFailure: () => {},
    });
  }

  // Filter actions
  function submitSearch(value: string) {
    applyFilter("search", value || undefined);
    return opts.runtime.runCommand(
      loadJobsEffect(
        loadJobsRequestEffect().pipe(
          Effect.tap((authority) =>
            Effect.sync(() => {
              if (
                value.trim() &&
                authority === publishedJobsAuthority &&
                authority.jobs.length === 0
              )
                reportCoreAction("search_empty");
            }),
          ),
        ),
      ),
      {
        operation: "submit Roborev search",
        safeContext: { owner: opts.owner },
        onFailure: () => {},
      },
    );
  }

  function setFilter(key: StringFilterKey, value: string | undefined): void;
  function setFilter(key: BooleanFilterKey, value: boolean): void;
  function setFilter(
    key: FilterKey,
    value: string | boolean | undefined,
  ): void {
    applyFilter(key, value);
    loadJobs();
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
    if (filterScope() !== previousScope) loadedLimit = DEFAULT_PAGE_LIMIT;
  }

  function clearFilters(): void {
    const previousScope = filterScope();
    filterRepo = undefined;
    filterBranch = undefined;
    filterStatus = undefined;
    filterSearch = {};
    filterJobType = undefined;
    if (filterScope() !== previousScope) loadedLimit = DEFAULT_PAGE_LIMIT;
    loadJobs();
  }

  function setRepoBranchFilter(
    repo: string | undefined,
    branch: string | undefined,
  ): void {
    const previousScope = filterScope();
    filterRepo = repo;
    filterBranch = branch;
    if (filterScope() !== previousScope) loadedLimit = DEFAULT_PAGE_LIMIT;
    loadJobs();
  }

  function setSortColumn(col: SortColumn): void {
    if (sortColumn === col) {
      sortDirection = sortDirection === "asc" ? "desc" : "asc";
    } else {
      sortColumn = col;
      sortDirection = DESCENDING_FIRST.has(col) ? "desc" : "asc";
    }
    loadedLimit = DEFAULT_PAGE_LIMIT;
    reloadSortedJobs();
  }

  function reloadSortedJobs(): void {
    sortPending = true;
    sortError = null;
    loadJobs();
  }

  // Job actions
  const fetchJobAuthority = Effect.fn("RoborevJobs.fetchJobAuthority")(
    function* (id: number) {
      const result = yield* executeRoborevRequest(
        "load authoritative Roborev job",
        (signal) =>
          api.listJobs(
            {
              id,
              limit: 1,
              omit_prompt: "true",
            } satisfies ListJobsQuery,
            { signal },
          ),
      ).pipe(
        Effect.catchTag("RoborevHTTPError", (cause) =>
          Effect.fail(
            RoborevResponseError.make({
              operation: "load authoritative Roborev job",
              message: "Failed to revalidate job",
              cause,
            }),
          ),
        ),
      );
      return result.jobs?.[0];
    },
  );

  // The page reload builds its query when reconciliation starts. A query built
  // before the mutation would miss a sort or filter the user changed while it
  // ran, and its newer generation would discard that change's reload. The
  // reload holds the loading state, so a page of older jobs waits for it: a
  // page appended first would change the list size the reload was built for,
  // and publishing would discard the reload's rows.
  const reconcileJobMutation = <A>(
    id: number,
    acknowledged: Option.Option<A>,
    observedValue: A,
    isApplied: (job: ReviewJob) => boolean,
  ) =>
    Effect.all(
      {
        // A failed lookup must not interrupt the page reload: the reload has
        // replaced any pending sort reload, and only its outcome settles
        // that sort. The lookup failure is reported once both finish.
        target: Effect.result(fetchJobAuthority(id)),
        page: Effect.suspend(() => {
          const request = startLoading();
          return refreshJobsAuthority(buildQuery()).pipe(
            Effect.ensuring(Effect.sync(() => finishLoading(request))),
          );
        }),
      },
      { concurrency: "unbounded" },
    ).pipe(
      Effect.flatMap(({ target }) => Effect.fromResult(target)),
      Effect.map((target) =>
        target !== undefined && isApplied(target)
          ? Option.some(Option.getOrElse(acknowledged, () => observedValue))
          : Option.none<A>(),
      ),
    );

  const cancelJobEffect = (id: number) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      const observedValue = { success: true } satisfies CancelJobResponse;
      const response = yield* workflow.mutate({
        key: `job:${id}`,
        operation: "cancel Roborev job",
        mutation: executeRoborevRequest("cancel Roborev job", (signal) =>
          api.cancelJob({ job_id: id }, { signal }),
        ).pipe(
          Effect.catchTag("RoborevHTTPError", (cause) =>
            Effect.fail(
              RoborevMutationError.make({
                operation: "cancel Roborev job",
                cause,
              }),
            ),
          ),
        ),
        reconcile: (acknowledged) =>
          reconcileJobMutation(
            id,
            acknowledged,
            observedValue,
            (job) => job.status === "canceled",
          ),
        onAcknowledgedRefreshFailure: () =>
          Effect.sync(() =>
            opts.onError?.(
              "Job was canceled, but the refreshed job list is unavailable",
            ),
          ),
      });
      yield* Effect.sync(() => {
        if (selectedJobId === id) selectedReviewRevision += 1;
      });
      return response;
    });

  function cancelJob(id: number): void {
    opts.runtime.runCommand(cancelJobEffect(id), {
      operation: "cancel Roborev job",
      safeContext: { job_id: id, owner: opts.owner },
      onFailure: (failure) =>
        opts.onError?.(
          roborevMutationFailureMessage("Failed to cancel job", failure),
        ),
    });
  }

  const rerunJobEffect = (id: number, agent?: string) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      const requestID = globalThis.crypto.randomUUID();
      const submit = executeRoborevRequest("rerun Roborev job", (signal) =>
        api.rerunJob(
          { job_id: id, request_id: requestID, ...(agent && { agent }) },
          { signal },
        ),
      ).pipe(
        Effect.catchTag("RoborevHTTPError", (cause) =>
          Effect.fail(
            RoborevMutationError.make({
              operation: "rerun Roborev job",
              cause,
            }),
          ),
        ),
      );
      const response = yield* workflow.mutate({
        key: `job:${id}`,
        operation: "rerun Roborev job",
        mutation: submit,
        reconcile: (acknowledged) =>
          Option.match(acknowledged, {
            onNone: () => submit,
            onSome: Effect.succeed,
          }).pipe(
            Effect.flatMap((result) =>
              reconcileJobMutation(
                result.job_id,
                Option.some(result),
                result,
                () => true,
              ),
            ),
          ),
        onAcknowledgedRefreshFailure: () =>
          Effect.sync(() =>
            opts.onError?.(
              "Job was rerun, but the refreshed job list is unavailable",
            ),
          ),
      });
      yield* Effect.sync(() => {
        if (selectedJobId === id) selectedReviewRevision += 1;
      });
      if (response.job_id !== id) {
        yield* Effect.sync(() => opts.navigate(response.job_id));
      }
      return response;
    });

  function rerunJob(id: number, agent?: string): void {
    if (rerunningJobIds.has(id)) return;
    rerunningJobIds = new Set(rerunningJobIds).add(id);
    const rerun = rerunJobEffect(id, agent).pipe(
      Effect.ensuring(
        Effect.sync(() => {
          const next = new Set(rerunningJobIds);
          next.delete(id);
          rerunningJobIds = next;
        }),
      ),
    );
    opts.runtime.runCommand(rerun, {
      operation: "rerun Roborev job",
      safeContext: { job_id: id, owner: opts.owner },
      onFailure: (failure) =>
        opts.onError?.(
          roborevMutationFailureMessage("Failed to rerun job", failure),
        ),
    });
  }

  function isRerunning(id: number): boolean {
    return rerunningJobIds.has(id);
  }

  const fetchPanelMembersEffect = (runUuid: string) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      yield* workflow.panel(opts.owner, runUuid, {
        onStart: Effect.sync(() => {
          loadingMembers = { ...loadingMembers, [runUuid]: true };
          const startedErrors = { ...panelMemberErrors };
          delete startedErrors[runUuid];
          panelMemberErrors = startedErrors;
        }),
        read: executeRoborevRequest("load Roborev panel members", (signal) =>
          api.listJobs(
            {
              panel_run: runUuid,
              limit: 0,
              omit_prompt: "true",
              omit_stats: "true",
              include_findings: "true",
            },
            { signal },
          ),
        ).pipe(
          retryIdempotentRead,
          Effect.catchTag("RoborevHTTPError", (cause) =>
            Effect.fail(
              RoborevResponseError.make({
                operation: "load Roborev panel members",
                message: "Failed to load panel members",
                cause,
              }),
            ),
          ),
          Effect.map((result) =>
            (result.jobs ?? [])
              .filter((job) => job.panel_role === "member")
              .sort(
                (a, b) =>
                  (a.panel_member_index ?? 0) - (b.panel_member_index ?? 0),
              ),
          ),
        ),
        onSuccess: (members) =>
          Effect.sync(() => {
            panelMembers = { ...panelMembers, [runUuid]: members };
            const memberErrors = { ...panelMemberErrors };
            delete memberErrors[runUuid];
            panelMemberErrors = memberErrors;
            adjustHiddenHighlight(runUuid);
          }),
        onFailure: (failure) =>
          Effect.sync(() => {
            const message =
              failure instanceof Error ? failure.message : String(failure);
            panelMemberErrors = { ...panelMemberErrors, [runUuid]: message };
            opts.onError?.(message);
          }),
        onSettled: Effect.sync(() => {
          loadingMembers = { ...loadingMembers, [runUuid]: false };
        }),
      });
    });

  function fetchPanelMembers(runUuid: string): void {
    opts.runtime.runCommand(fetchPanelMembersEffect(runUuid), {
      operation: "load Roborev panel members",
      safeContext: { owner: opts.owner },
      onFailure: () => {},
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
    if (
      !open &&
      panelMembers[runUuid] === undefined &&
      loadingMembers[runUuid] !== true
    ) {
      fetchPanelMembers(runUuid);
    }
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
        ? listedJobs.find(
            (job) => isPanelParent(job) && job.panel_run_uuid === runUuid,
          )
        : getPanelParentForMemberId(highlightedJobId);
    highlightedJobId = parent?.id;
  }

  function isPanelExpanded(runUuid: string): boolean {
    return expandedPanels[runUuid] === true;
  }

  function getPanelMembers(runUuid: string): ReviewJob[] | undefined {
    return panelMembers[runUuid];
  }

  function getPanelMemberError(runUuid: string): string | undefined {
    return panelMemberErrors[runUuid];
  }

  function isLoadingMembers(runUuid: string): boolean {
    return loadingMembers[runUuid] === true;
  }

  // Selection — setSelectedJobId sets state only (no
  // navigation), used by the route-sync effect to avoid
  // an infinite effect_update_depth_exceeded cycle.
  function setSelectedJobId(id: number | undefined): void {
    selectedJobId = id;
  }

  function selectJob(id: number): void {
    selectedJobId = id;
    highlightedJobId = id;
    opts.navigate(id);
  }

  function deselectJob(): void {
    selectedJobId = undefined;
    opts.navigate();
  }

  const connectEventStreamEffect = (baseUrl: string, eventOwner: string) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      const liveReconcileOwner = `${eventOwner}:reconcile`;
      // Stream reconciliation has independent latest-request ownership. UI
      // filtering, pagination, and refreshes intentionally cancel one another,
      // but must never interrupt the stream callback that keeps live state in
      // sync.
      const reconcile = (owner: string) =>
        loadJobsRequestEffect(owner, false).pipe(
          Effect.asVoid,
          Effect.provideService(RoborevWorkflow, workflow),
          Effect.mapError((cause) =>
            RoborevStreamError.make({
              operation: "reconcile Roborev jobs from live events",
              retryable: true,
              cause,
            }),
          ),
        );
      yield* workflow.connectEvents({
        owner: eventOwner,
        baseUrl,
        onInitialOpen: reconcile(eventOwner),
        onOpen: Effect.sync(() => {
          if (activeEventOwner !== eventOwner) return;
          eventStreamConnected = true;
        }),
        onEvent: (event) =>
          Effect.sync(() => {
            if (
              activeEventOwner === eventOwner &&
              selectedJobId !== undefined &&
              (selectedJobId === event.job_id ||
                event.type === "review.updated" ||
                event.type === "review.commented")
            ) {
              selectedReviewRevision += 1;
            }
          }),
        onEventReconcile: reconcile(liveReconcileOwner),
        onReconnect: () =>
          Effect.sync(() => {
            if (
              activeEventOwner === eventOwner &&
              selectedJobId !== undefined
            ) {
              // The connection may have missed any job or review-state event
              // while it was down, so revalidate the selected authority once
              // before resuming the stream.
              selectedReviewRevision += 1;
            }
          }).pipe(Effect.andThen(reconcile(eventOwner))),
        onError: () =>
          Effect.sync(() => {
            if (activeEventOwner !== eventOwner) return;
            eventStreamConnected = false;
          }),
      });
    });

  function connectEventStream(baseUrl: string): string {
    const eventOwner = makeRoborevOwner(`${opts.owner}:events`);
    activeEventOwner = eventOwner;
    eventStreamConnected = false;
    opts.runtime.runCommand(connectEventStreamEffect(baseUrl, eventOwner), {
      operation: "connect Roborev event stream",
      safeContext: { owner: eventOwner },
      onFailure: () => {
        if (activeEventOwner !== eventOwner) return;
        eventStreamConnected = false;
      },
    });
    return eventOwner;
  }

  const disconnectEventStreamEffect = (eventOwner: string) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      yield* workflow.stop(eventOwner);
      yield* workflow.stop(`${eventOwner}:reconcile`);
      yield* Effect.sync(() => {
        if (activeEventOwner !== eventOwner) return;
        activeEventOwner = undefined;
        eventStreamConnected = false;
      });
    });

  function disconnectEventStream(eventOwner: string): void {
    opts.runtime.runCommand(disconnectEventStreamEffect(eventOwner), {
      operation: "disconnect Roborev event stream",
      safeContext: { owner: eventOwner },
      onFailure: () => {},
    });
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
    if (idx < visibleJobs.length - 1) {
      selectJob(visibleJobs[idx + 1]!.id);
    }
  }

  function selectPrevJob(): void {
    const visibleJobs = getVisibleJobs();
    if (visibleJobs.length === 0) return;
    if (selectedJobId === undefined) {
      selectJob(visibleJobs[visibleJobs.length - 1]!.id);
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === selectedJobId);
    if (idx > 0) {
      selectJob(visibleJobs[idx - 1]!.id);
    }
  }

  function getVisibleJobs(): ReviewJob[] {
    const visible: ReviewJob[] = [];
    for (const job of listedJobs) {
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
    Map.groupBy(getVisibleJobs(), (job) => job.repo_id),
  );

  // Highlight navigation (j/k without opening drawer)
  function highlightJob(id: number): void {
    highlightedJobId = id;
  }

  function highlightNextJob(visibleJobs = getVisibleJobs()): void {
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

  function highlightPrevJob(visibleJobs = getVisibleJobs()): void {
    if (visibleJobs.length === 0) return;
    if (highlightedJobId === undefined) {
      highlightedJobId = visibleJobs[visibleJobs.length - 1]!.id;
      return;
    }
    const idx = visibleJobs.findIndex((j) => j.id === highlightedJobId);
    if (idx > 0) {
      highlightedJobId = visibleJobs[idx - 1]!.id;
    }
  }

  // Getters
  function getJobs(): ReviewJob[] {
    return jobs;
  }
  function isLoading(): boolean {
    return loading;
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
      getError() === null &&
      jobs.length === 0 &&
      !getFilterRepo() &&
      !getFilterBranch() &&
      !getFilterStatus() &&
      !getFilterSearch() &&
      !getFilterJobType() &&
      !(
        getFilterHideClosed() &&
        stats.closed + stats.failed + stats.canceled > 0
      )
    );
  }
  function getHasMore(): boolean {
    return hasMore;
  }
  function getStats(): JobStats {
    return stats;
  }
  function getFilteredStatusCounts(): JobStatusCounts | undefined {
    return filteredStatusCounts;
  }
  function usesFilteredStatusCounts(): boolean {
    return hasActiveFilters();
  }
  function getError(): DaemonLoadFailure | null {
    return storeError;
  }
  function getLoadMoreError(): string | null {
    return loadMoreError;
  }
  function isSortPending(): boolean {
    return sortPending;
  }
  function getSortError(): string | null {
    return sortError;
  }
  function getSelectedJobId(): number | undefined {
    return selectedJobId;
  }
  function getSelectedReviewRevision(): number {
    return selectedReviewRevision;
  }
  function getHighlightedJobId(): number | undefined {
    return highlightedJobId;
  }
  function getFilterRepo(): string | undefined {
    return filterRepo;
  }
  function getFilterBranch(): string | undefined {
    return filterBranch;
  }
  function getFilterStatus(): string | undefined {
    return filterStatus;
  }
  function getFilterSearch(): string | undefined {
    return filterSearch.value;
  }
  function getFilterHideClosed(): boolean {
    return booleanFilterPreferences.hideClosed;
  }
  function getFilterJobType(): string | undefined {
    return filterJobType;
  }
  function getFilterShowAutoDesign(): boolean {
    return booleanFilterPreferences.showAutoDesign;
  }
  function getSortColumn(): SortColumn {
    return sortColumn;
  }
  function getSortDirection(): SortDirection {
    return sortDirection;
  }
  function areAllJobsLoaded(): boolean {
    return allResultsLoaded;
  }
  function isEventStreamConnected(): boolean {
    return eventStreamConnected;
  }

  function dispose(): void {
    if (disposed) return;
    disposed = true;
    booleanFilterSubscribers.delete(filterOwner);
  }

  booleanFilterSubscribers.set(filterOwner, () => {
    if (!disposed) {
      loadedLimit = DEFAULT_PAGE_LIMIT;
      loadJobs();
    }
  });

  return {
    getJobs,
    getVisibleJobs,
    getGridGroups: () => gridGroups,
    getPageScope: () => pageScope,
    trackGridAnchor,
    isLoading,
    hasLoadedJobs,
    isFirstReviewEligible,
    getHasMore,
    getStats,
    getFilteredStatusCounts,
    usesFilteredStatusCounts,
    getError,
    getLoadMoreError,
    isSortPending,
    getSortError,
    getSelectedJobId,
    getSelectedReviewRevision,
    getHighlightedJobId,
    getFilterRepo,
    getFilterBranch,
    getFilterStatus,
    getFilterSearch,
    getFilterHideClosed,
    getFilterJobType,
    getFilterShowAutoDesign,
    getSortColumn,
    getSortDirection,
    areAllJobsLoaded,
    isEventStreamConnected,
    dispose,
    togglePanel,
    ensurePanelMembers,
    setPanelMemberInterest,
    refreshPanelMembers,
    isPanelExpanded,
    getPanelMembers,
    getPanelMemberError,
    isLoadingMembers,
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
    loadJobsEffect,
    loadMore,
    loadMoreEffect,
    setFilter,
    submitSearch,
    setRepoBranchFilter,
    clearFilters,
    setSortColumn,
    retrySort: reloadSortedJobs,
    cancelJob,
    cancelJobEffect,
    rerunJob,
    rerunJobEffect,
    isRerunning,
    setSelectedJobId,
    selectJob,
    deselectJob,
    selectNextJob,
    selectPrevJob,
    highlightJob,
    highlightNextJob,
    highlightPrevJob,
    connectEventStream,
    connectEventStreamEffect,
    disconnectEventStream,
    disconnectEventStreamEffect,
  };
}

export type JobsStore = ReturnType<typeof createJobsStore>;
