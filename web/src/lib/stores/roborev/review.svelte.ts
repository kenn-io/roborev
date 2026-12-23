import { copyToClipboard } from "@kenn-io/kit-ui";
import { reportCoreAction, reportErrorShown } from "../../utils/app-opened";
import {
  executeRoborevRequest,
  isAbortError,
  retryIdempotentRead,
  RoborevHTTPError,
} from "../../api/client";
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
  createRoborevWorkflow,
  makeRoborevOwner,
  RoborevMutationError,
  roborevMutationFailureMessage,
  RoborevResponseError,
  type RoborevWorkflow,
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
  workflow?: RoborevWorkflow;
  owner?: string;
  onError?: (msg: string) => void;
  refreshJobs?: () => Promise<void>;
}

export function createReviewStore(opts: ReviewStoreOptions = {}) {
  const api = opts.api ?? {
    addComment: addCommentRequest,
    closeReview: closeReviewRequest,
    getReview: getReviewRequest,
    getReviewProjection: getReviewProjectionRequest,
    listJobs: listJobsRequest,
  };
  const ownsWorkflow = opts.workflow === undefined;
  const workflow = opts.workflow ?? createRoborevWorkflow();
  const owner = opts.owner ?? makeRoborevOwner("roborev-review");

  // State
  let review = $state.raw<Review | null>(null);
  let selectedJob = $state.raw<ReviewJob | null>(null);
  let responses = $state.raw<ReviewResponse[]>([]);
  let loading = $state(false);
  let selectedJobId = $state<number | undefined>(undefined);
  let reviewNotFound = $state(false);
  let storeError = $state<string | null>(null);
  let activeLoad: { jobId: number; pending: boolean } | undefined;

  async function readOptional404<A>(
    operation: string,
    failureMessage: string,
    request: (signal: AbortSignal) => Promise<A>,
    signal: AbortSignal,
  ): Promise<A | undefined> {
    try {
      return await retryIdempotentRead(
        (attemptSignal) =>
          executeRoborevRequest(operation, request, attemptSignal),
        signal,
      );
    } catch (cause) {
      if (cause instanceof RoborevHTTPError) {
        if (cause.status === 404) return undefined;
        throw new RoborevResponseError(operation, failureMessage, cause);
      }
      throw cause;
    }
  }

  async function fetchReviewAuthority(
    jobId: number,
    parentSignal: AbortSignal,
  ): Promise<ReviewAuthority> {
    // The parallel reads share a child signal, so a failed required read
    // cancels its siblings instead of leaving them running.
    const reads = new AbortController();
    const abortReads = () => reads.abort();
    if (parentSignal.aborted) reads.abort();
    else parentSignal.addEventListener("abort", abortReads, { once: true });
    try {
      return await fetchReviewAuthorityReads(jobId, reads.signal);
    } finally {
      parentSignal.removeEventListener("abort", abortReads);
      reads.abort();
    }
  }

  async function fetchReviewAuthorityReads(
    jobId: number,
    signal: AbortSignal,
  ): Promise<ReviewAuthority> {
    const readJob = (attemptSignal: AbortSignal) =>
      executeRoborevRequest(
        "GET Roborev review job",
        (requestSignal) =>
          api.listJobs({ id: jobId, limit: 1 } satisfies ListJobsQuery, {
            signal: requestSignal,
          }),
        attemptSignal,
      );

    const jobPromise = readJob(signal).then(
      (value) => ({ ok: true as const, value }),
      (error: unknown) => ({ ok: false as const, error }),
    );
    const [fetchedReview, fetchedProjection, initialJob] = await Promise.all([
      readOptional404(
        "GET Roborev review",
        "Failed to load review",
        (s) => api.getReview({ job_id: jobId }, { signal: s }),
        signal,
      ),
      readOptional404(
        "GET Roborev review projection",
        "Failed to load review comments",
        (s) => api.getReviewProjection({ job_id: jobId }, { signal: s }),
        signal,
      ),
      jobPromise,
    ]);

    if (fetchedReview === undefined) {
      let first = true;
      const job = await retryIdempotentRead(async (attemptSignal) => {
        if (first) {
          first = false;
          if (initialJob.ok) return initialJob.value;
          throw initialJob.error;
        }
        return await readJob(attemptSignal);
      }, signal);
      return {
        review: null,
        selectedJob: job.jobs?.[0] ?? null,
        responses: fetchedProjection?.responses ?? [],
        reviewNotFound: true,
      };
    }

    if (fetchedProjection === undefined) {
      throw new RoborevResponseError(
        "GET Roborev review projection",
        "Failed to load review comments",
        new Error("Review projection was not found"),
      );
    }

    const fetchedJob = initialJob.ok
      ? (initialJob.value.jobs?.[0] ?? fetchedReview.job ?? null)
      : (fetchedReview.job ?? null);
    return {
      review: fetchedReview,
      selectedJob: fetchedJob,
      responses: fetchedProjection.responses ?? [],
      reviewNotFound: false,
    };
  }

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

  function publishReviewAuthority(
    jobId: number,
    authority: ReviewAuthority,
  ): void {
    if (selectedJobId !== jobId) return;
    loadFailureReportedJobId = undefined;
    review = authority.review;
    selectedJob = authority.selectedJob;
    responses = [...authority.responses];
    reviewNotFound = authority.reviewNotFound;
    storeError = null;
  }

  async function reconcileReview(
    jobId: number,
    signal: AbortSignal,
  ): Promise<ReviewAuthority> {
    const authority = await fetchReviewAuthority(jobId, signal);
    publishReviewAuthority(jobId, authority);
    return authority;
  }

  async function loadReview(jobId: number): Promise<void> {
    if (activeLoad?.jobId === jobId) {
      activeLoad.pending = true;
      return;
    }
    const current = { jobId, pending: false };
    activeLoad = current;
    try {
      await workflow.review(owner, async (signal) => {
        try {
          do {
            current.pending = false;
            try {
              await reconcileReview(jobId, signal);
            } catch (cause) {
              if (signal.aborted || isAbortError(cause)) return;
              if (selectedJobId === jobId) {
                storeError = "Failed to load review";
                if (loadFailureReportedJobId !== jobId) {
                  loadFailureReportedJobId = jobId;
                  reportErrorShown("review_viewed");
                }
              }
            }
            if (selectedJobId === jobId) loading = false;
          } while (
            current.pending &&
            selectedJobId === jobId &&
            !signal.aborted
          );
        } finally {
          if (selectedJobId === undefined || selectedJobId === jobId) {
            loading = false;
          }
        }
      });
    } catch (cause) {
      if (!isAbortError(cause)) opts.onError?.("Failed to load review");
    } finally {
      if (activeLoad === current) activeLoad = undefined;
    }
  }

  function closeReview(jobId: number): Promise<void> {
    if (selectedJobId !== jobId || review?.job_id !== jobId) {
      opts.onError?.("Failed to close review");
      return Promise.resolve();
    }
    const closed = !review.closed;
    return workflow
      .mutate({
        key: `review:${jobId}`,
        operation: "close Roborev review",
        mutation: async (signal) => {
          try {
            await executeRoborevRequest(
              "close Roborev review",
              (requestSignal) =>
                api.closeReview(
                  { job_id: jobId, closed },
                  { signal: requestSignal },
                ),
              signal,
            );
            return closed;
          } catch (cause) {
            if (cause instanceof RoborevHTTPError) {
              throw new RoborevMutationError("close Roborev review", cause);
            }
            throw cause;
          }
        },
        reconcile: async (acknowledged, signal) => {
          const authority = await reconcileReview(jobId, signal);
          if (authority.review?.closed === closed) {
            return {
              found: true,
              value: acknowledged.acknowledged ? acknowledged.value : closed,
            };
          }
          return { found: false };
        },
        onAcknowledgedRefreshFailure: () => {
          reportErrorShown("review_closed");
          opts.onError?.(
            "Review state changed, but the refreshed review is unavailable",
          );
        },
      })
      .then(
        async () => {
          if (closed) reportCoreAction("review_closed");
          await opts.refreshJobs?.();
        },
        (failure: unknown) => {
          if (isAbortError(failure)) return;
          reportErrorShown("review_closed");
          opts.onError?.(
            roborevMutationFailureMessage("Failed to close review", failure),
          );
        },
      );
  }

  function addComment(
    jobId: number,
    text: string,
    callbacks?: {
      readonly onSuccess?: () => void;
      readonly onFailure?: () => void;
    },
  ): Promise<void> {
    let baselineResponseIDs: ReadonlySet<number> | undefined;
    return workflow
      .mutate({
        key: `review:${jobId}`,
        operation: "add Roborev comment",
        mutation: async (signal) => {
          // Reads the submitted job's own comments when the request runs, so an
          // older identical comment can't pass for the new one after a job switch.
          const existing = (await reconcileReview(jobId, signal)).responses;
          baselineResponseIDs = new Set(existing.map((r) => r.id));
          try {
            const created = await executeRoborevRequest(
              "add Roborev comment",
              (requestSignal) =>
                api.addComment(
                  { job_id: jobId, commenter: "web", comment: text },
                  { signal: requestSignal },
                ),
              signal,
            );
            callbacks?.onSuccess?.();
            return created;
          } catch (cause) {
            if (cause instanceof RoborevHTTPError) {
              throw new RoborevMutationError("add Roborev comment", cause);
            }
            throw cause;
          }
        },
        reconcile: async (acknowledged, signal) => {
          const authority = await reconcileReview(jobId, signal);
          const accepted = authority.responses.find(
            (candidate) =>
              baselineResponseIDs?.has(candidate.id) === false &&
              candidate.responder === "web" &&
              candidate.response === text,
          );
          if (accepted === undefined) return { found: false };
          if (!acknowledged.acknowledged) callbacks?.onSuccess?.();
          return {
            found: true,
            value: acknowledged.acknowledged ? acknowledged.value : accepted,
          };
        },
        onAcknowledgedRefreshFailure: () => {
          opts.onError?.(
            "Comment was added, but the refreshed review is unavailable",
          );
        },
      })
      .then(
        (response) => {
          if (
            selectedJobId !== jobId ||
            responses.some((candidate) => candidate.id === response.id)
          ) {
            return;
          }
          responses = [...responses, response];
        },
        (failure: unknown) => {
          if (!isAbortError(failure)) {
            opts.onError?.(
              roborevMutationFailureMessage("Failed to add comment", failure),
            );
          }
          callbacks?.onFailure?.();
        },
      );
  }

  function copyOutput(): void {
    const output = review?.output ?? "";
    const failed = () => opts.onError?.("Failed to copy review output");
    if (output === "") {
      failed();
      return;
    }
    void copyToClipboard(output).then((copied) => {
      if (!copied) failed();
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
      workflow.stopReview(owner);
    }
  }

  function dispose(): void {
    if (ownsWorkflow) workflow.dispose();
    else workflow.stopReview(owner);
  }

  return {
    getReview: () => review,
    getSelectedJob: () => selectedJob,
    getResponses: () => responses,
    isLoading: () => loading,
    getSelectedJobId: () => selectedJobId,
    reportRendererFailure,
    retryRenderer,
    isReviewNotFound: () => reviewNotFound,
    getError: () => storeError,
    getPrompt: () => review?.prompt ?? selectedJob?.prompt ?? "",
    getOutput: () => review?.output ?? "",
    isClosed: () => review?.closed ?? false,
    loadReview,
    closeReview,
    addComment,
    copyOutput,
    setSelectedJobId,
    dispose,
  };
}

export type ReviewStore = ReturnType<typeof createReviewStore>;
