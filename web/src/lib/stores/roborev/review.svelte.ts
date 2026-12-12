import { reportCoreAction, reportErrorShown } from "../../utils/app-opened";
import { Clipboard } from "@effect/platform-browser";
import { Effect, Option } from "effect";
import type { AppRuntime } from "../../runtime/runtime";
import { executeRoborevRequest } from "../../api/client";
import { retryIdempotentRead } from "../../api/retry-policy";
import { addComment as addCommentRequest } from "../../api/generated/comments/comments";
import { listJobs as listJobsRequest } from "../../api/generated/jobs/jobs";
import type {
  ListJobsParams,
  Response as ReviewResponse,
  Review,
  ReviewJob,
} from "../../api/generated/models";
import {
  closeReview as closeReviewRequest,
  getReview as getReviewRequest,
} from "../../api/generated/reviews/reviews";
import { getReviewProjection as getReviewProjectionRequest } from "../../api/generated/web-ui/web-ui";
import {
  RoborevMutationError,
  roborevMutationFailureMessage,
  RoborevResponseError,
  RoborevWorkflow,
} from "./workflow";

type ListJobsQuery = ListJobsParams;

interface ReviewAuthority {
  readonly review: Review | null;
  readonly selectedJob: ReviewJob | null;
  readonly responses: ReadonlyArray<ReviewResponse>;
  readonly reviewNotFound: boolean;
}

export interface ReviewStoreOptions {
  api?: {
    readonly addComment: typeof addCommentRequest;
    readonly closeReview: typeof closeReviewRequest;
    readonly getReview: typeof getReviewRequest;
    readonly getReviewProjection: typeof getReviewProjectionRequest;
    readonly listJobs: typeof listJobsRequest;
  };
  runtime: AppRuntime;
  owner: string;
  onError?: (msg: string) => void;
  refreshJobs?: () => Effect.Effect<void, never, RoborevWorkflow>;
}

export function createReviewStore(opts: ReviewStoreOptions) {
  const api = opts.api ?? {
    addComment: addCommentRequest,
    closeReview: closeReviewRequest,
    getReview: getReviewRequest,
    getReviewProjection: getReviewProjectionRequest,
    listJobs: listJobsRequest,
  };

  // State
  let review = $state.raw<Review | null>(null);
  let selectedJob = $state.raw<ReviewJob | null>(null);
  let responses = $state.raw<ReviewResponse[]>([]);
  let loading = $state(false);
  let selectedJobId = $state<number | undefined>(undefined);
  let reviewNotFound = $state(false);
  let storeError = $state<string | null>(null);
  let activeLoad: { jobId: number; pending: boolean } | undefined;

  const fetchReviewAuthority = Effect.fn("RoborevReview.fetchAuthority")(
    function* (jobId: number) {
      const jobRead = executeRoborevRequest(
        "GET Roborev review job",
        (signal) =>
          api.listJobs({ id: jobId, limit: 1 } satisfies ListJobsQuery, {
            signal,
          }),
      );
      const result = yield* Effect.all(
        {
          review: executeRoborevRequest("GET Roborev review", (signal) =>
            api.getReview({ job_id: jobId }, { signal }),
          ).pipe(
            retryIdempotentRead,
            Effect.map(Option.some),
            Effect.catchTag("RoborevHTTPError", (cause) =>
              cause.status === 404
                ? Effect.succeed(Option.none<Review>())
                : Effect.fail(
                    RoborevResponseError.make({
                      operation: "GET Roborev review",
                      message: "Failed to load review",
                      cause,
                    }),
                  ),
            ),
          ),
          projection: executeRoborevRequest(
            "GET Roborev review projection",
            (signal) => api.getReviewProjection({ job_id: jobId }, { signal }),
          ).pipe(
            retryIdempotentRead,
            Effect.map(Option.some),
            Effect.catchTag("RoborevHTTPError", (cause) =>
              cause.status === 404
                ? Effect.succeed(Option.none())
                : Effect.fail(
                    RoborevResponseError.make({
                      operation: "GET Roborev review projection",
                      message: "Failed to load review comments",
                      cause,
                    }),
                  ),
            ),
          ),
          job: Effect.result(jobRead),
        },
        { concurrency: "unbounded" },
      );

      if (Option.isNone(result.review)) {
        let first = true;
        const job = yield* Effect.suspend(() => {
          if (!first) return jobRead;
          first = false;
          return Effect.fromResult(result.job);
        }).pipe(retryIdempotentRead);
        return {
          review: null,
          selectedJob: job.jobs?.[0] ?? null,
          responses: Option.isSome(result.projection)
            ? result.projection.value.responses
            : [],
          reviewNotFound: true,
        } satisfies ReviewAuthority;
      }
      if (Option.isNone(result.projection)) {
        return yield* Effect.fail(
          RoborevResponseError.make({
            operation: "GET Roborev review projection",
            message: "Failed to load review comments",
            cause: new Error("Review projection was not found"),
          }),
        );
      }
      const fetchedReview = result.review.value;
      const job = yield* Effect.option(Effect.fromResult(result.job));
      const fetchedJob = Option.isSome(job)
        ? (job.value.jobs?.[0] ?? fetchedReview.job ?? null)
        : (fetchedReview.job ?? null);
      return {
        review: fetchedReview,
        selectedJob: fetchedJob,
        responses: result.projection.value.responses ?? [],
        reviewNotFound: false,
      } satisfies ReviewAuthority;
    },
  );

  // Reloads repeat a failure already on screen; count it once per selection.
  let loadFailureReportedJobId: number | undefined;
  // Review reloads and tab switches remount the renderer alert for the same
  // selection, so its failure counts once per selection and once per Retry.
  let rendererFailureReported = false;

  function reportRendererFailure(): void {
    if (rendererFailureReported) return;
    rendererFailureReported = true;
    reportErrorShown("review_viewed");
  }

  function retryRenderer(): void {
    rendererFailureReported = false;
  }

  const publishReviewAuthority = (jobId: number, authority: ReviewAuthority) =>
    Effect.sync(() => {
      if (selectedJobId !== jobId) return;
      loadFailureReportedJobId = undefined;
      review = authority.review;
      selectedJob = authority.selectedJob;
      responses = [...authority.responses];
      reviewNotFound = authority.reviewNotFound;
      storeError = null;
    });

  const reconcileReview = (jobId: number) =>
    fetchReviewAuthority(jobId).pipe(
      Effect.tap((authority) => publishReviewAuthority(jobId, authority)),
    );

  const loadReviewEffect = (jobId: number) =>
    Effect.suspend(() => {
      if (activeLoad?.jobId === jobId) {
        activeLoad.pending = true;
        return Effect.void;
      }
      const current = { jobId, pending: false };
      activeLoad = current;
      return loadReviewLoop(jobId, current).pipe(
        Effect.ensuring(
          Effect.sync(() => {
            if (activeLoad === current) activeLoad = undefined;
          }),
        ),
      );
    });

  const loadReviewLoop = (jobId: number, current: { pending: boolean }) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      return yield* workflow.review(
        opts.owner,
        jobId,
        Effect.gen(function* () {
          do {
            current.pending = false;
            yield* reconcileReview(jobId).pipe(
              Effect.catch(() =>
                Effect.sync(() => {
                  if (selectedJobId !== jobId) return;
                  storeError = "Failed to load review";
                  if (loadFailureReportedJobId !== jobId) {
                    loadFailureReportedJobId = jobId;
                    reportErrorShown("review_viewed");
                  }
                }),
              ),
            );
            yield* Effect.sync(() => {
              if (selectedJobId === jobId) loading = false;
            });
          } while (current.pending && selectedJobId === jobId);
        }).pipe(
          Effect.ensuring(
            Effect.sync(() => {
              if (selectedJobId !== undefined && selectedJobId !== jobId)
                return;
              loading = false;
            }),
          ),
        ),
      );
    });

  function loadReview(jobId: number): void {
    opts.runtime.runCommand(loadReviewEffect(jobId), {
      operation: "load Roborev review",
      safeContext: { job_id: jobId, owner: opts.owner },
      onFailure: () => opts.onError?.("Failed to load review"),
    });
  }

  const closeReviewEffect = (jobId: number, closed: boolean) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      return yield* workflow
        .mutate({
          key: `review:${jobId}`,
          operation: "close Roborev review",
          mutation: executeRoborevRequest("close Roborev review", (signal) =>
            api.closeReview({ job_id: jobId, closed }, { signal }),
          ).pipe(
            Effect.catchTag("RoborevHTTPError", (cause) =>
              Effect.fail(
                RoborevMutationError.make({
                  operation: "close Roborev review",
                  cause,
                }),
              ),
            ),
            Effect.as(closed),
          ),
          reconcile: (acknowledged) =>
            reconcileReview(jobId).pipe(
              Effect.map((authority) =>
                authority.review?.closed === closed
                  ? Option.some(Option.getOrElse(acknowledged, () => closed))
                  : Option.none<boolean>(),
              ),
            ),
          onAcknowledgedRefreshFailure: () =>
            Effect.sync(() => {
              reportErrorShown("review_closed");
              opts.onError?.(
                "Review state changed, but the refreshed review is unavailable",
              );
            }),
        })
        .pipe(
          Effect.tap(() =>
            Effect.sync(() => {
              if (closed) reportCoreAction("review_closed");
            }),
          ),
          Effect.tap(() => opts.refreshJobs?.() ?? Effect.void),
        );
    });

  function closeReview(jobId: number): void {
    if (selectedJobId !== jobId || review?.job_id !== jobId) {
      opts.onError?.("Failed to close review");
      return;
    }
    const closed = !review.closed;
    opts.runtime.runCommand(closeReviewEffect(jobId, closed), {
      operation: "close Roborev review",
      safeContext: { job_id: jobId, owner: opts.owner },
      onFailure: (failure) => {
        reportErrorShown("review_closed");
        opts.onError?.(
          roborevMutationFailureMessage("Failed to close review", failure),
        );
      },
    });
  }

  // Reads the submitted job's own comments when the request runs, so an older
  // identical comment can't pass for the new one after a job switch.
  const postComment = (
    jobId: number,
    text: string,
    setBaseline: (ids: ReadonlySet<number>) => void,
  ) =>
    Effect.gen(function* () {
      const existing =
        selectedJobId === jobId
          ? responses
          : (yield* reconcileReview(jobId)).responses;
      setBaseline(new Set(existing.map((r) => r.id)));
      return yield* executeRoborevRequest("add Roborev comment", (signal) =>
        api.addComment(
          { job_id: jobId, commenter: "web", comment: text },
          { signal },
        ),
      );
    });

  const addCommentEffect = (
    jobId: number,
    text: string,
    callbacks?: { readonly onSuccess?: () => void },
  ) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      let baselineResponseIDs: ReadonlySet<number> | undefined;
      const response = yield* workflow.mutate({
        key: `review:${jobId}`,
        operation: "add Roborev comment",
        mutation: postComment(jobId, text, (ids) => {
          baselineResponseIDs = ids;
        }).pipe(
          Effect.tap(() => Effect.sync(() => callbacks?.onSuccess?.())),
          Effect.catchTag("RoborevHTTPError", (cause) =>
            Effect.fail(
              RoborevMutationError.make({
                operation: "add Roborev comment",
                cause,
              }),
            ),
          ),
        ),
        reconcile: (acknowledged) =>
          reconcileReview(jobId).pipe(
            Effect.map((authority) => {
              const accepted = authority.responses.find(
                (candidate) =>
                  baselineResponseIDs?.has(candidate.id) === false &&
                  candidate.responder === "web" &&
                  candidate.response === text,
              );
              if (accepted !== undefined && Option.isNone(acknowledged))
                callbacks?.onSuccess?.();
              return accepted === undefined
                ? Option.none<ReviewResponse>()
                : Option.some(Option.getOrElse(acknowledged, () => accepted));
            }),
          ),
        onAcknowledgedRefreshFailure: () =>
          Effect.sync(() =>
            opts.onError?.(
              "Comment was added, but the refreshed review is unavailable",
            ),
          ),
      });
      yield* Effect.sync(() => {
        if (
          selectedJobId !== jobId ||
          responses.some((candidate) => candidate.id === response.id)
        )
          return;
        responses = [...responses, response];
      });
      return response;
    });

  function addComment(
    jobId: number,
    text: string,
    callbacks?: {
      readonly onSuccess?: () => void;
      readonly onFailure?: () => void;
    },
  ): void {
    opts.runtime.runCommand(
      addCommentEffect(jobId, text, callbacks).pipe(
        Effect.onInterrupt(() => Effect.sync(() => callbacks?.onFailure?.())),
      ),
      {
        operation: "add Roborev comment",
        safeContext: { job_id: jobId, owner: opts.owner },
        onFailure: (failure) => {
          opts.onError?.(
            roborevMutationFailureMessage("Failed to add comment", failure),
          );
          callbacks?.onFailure?.();
        },
      },
    );
  }

  const copyOutputEffect = (output: string) =>
    Effect.gen(function* () {
      const clipboard = yield* Clipboard.Clipboard;
      yield* clipboard.writeString(output);
    });

  function copyOutput(): void {
    opts.runtime.runCommand(copyOutputEffect(review?.output ?? ""), {
      operation: "copy Roborev review output",
      safeContext: { owner: opts.owner },
      onFailure: () => {},
    });
  }

  function setSelectedJobId(jobId: number | undefined): void {
    if (jobId !== selectedJobId) {
      activeLoad = undefined;
      loadFailureReportedJobId = undefined;
      rendererFailureReported = false;
      review = null;
      selectedJob = null;
      responses = [];
      reviewNotFound = false;
      storeError = null;
      loading = jobId !== undefined;
    }
    selectedJobId = jobId;
    if (jobId === undefined) {
      review = null;
      selectedJob = null;
      responses = [];
      reviewNotFound = false;
      opts.runtime.runCommand(
        Effect.gen(function* () {
          const workflow = yield* RoborevWorkflow;
          yield* workflow.stopReview(opts.owner);
        }),
        {
          operation: "stop Roborev review load",
          safeContext: { owner: opts.owner },
          onFailure: () => {},
        },
      );
    }
  }

  // Getters
  function getReview(): Review | null {
    return review;
  }
  function getResponses(): ReviewResponse[] {
    return responses;
  }
  function isLoading(): boolean {
    return loading;
  }
  function getSelectedJobId(): number | undefined {
    return selectedJobId;
  }
  function isReviewNotFound(): boolean {
    return reviewNotFound;
  }
  function getPrompt(): string {
    return review?.prompt ?? selectedJob?.prompt ?? "";
  }
  function getOutput(): string {
    return review?.output ?? "";
  }
  function isClosed(): boolean {
    return review?.closed ?? false;
  }
  function getError(): string | null {
    return storeError;
  }
  function getSelectedJob(): ReviewJob | null {
    return selectedJob;
  }

  return {
    getReview,
    getSelectedJob,
    getResponses,
    isLoading,
    getSelectedJobId,
    reportRendererFailure,
    retryRenderer,
    isReviewNotFound,
    getError,
    getPrompt,
    getOutput,
    isClosed,
    loadReview,
    loadReviewEffect,
    closeReview,
    closeReviewEffect,
    addComment,
    addCommentEffect,
    copyOutput,
    copyOutputEffect,
    setSelectedJobId,
  };
}

export type ReviewStore = ReturnType<typeof createReviewStore>;
