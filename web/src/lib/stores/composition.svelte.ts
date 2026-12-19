import { appPath } from "../base-path";
import type { SessionCapabilities } from "../api/session";
import {
  createDaemonStore,
  type DaemonStore,
  type DaemonStoreOptions,
} from "./roborev/daemon.svelte";
import {
  createJobsStore,
  type JobsStore,
  type JobsStoreOptions,
} from "./roborev/jobs.svelte";
import { createLogStore, type LogStore } from "./roborev/log.svelte";
import {
  createReviewStore,
  type ReviewStore,
  type ReviewStoreOptions as NativeReviewStoreOptions,
} from "./roborev/review.svelte";
import { createRoborevWorkflow, makeRoborevOwner } from "./roborev/workflow";

export function getSelectedJob(
  stores: ReviewStores,
  jobId: number | undefined,
) {
  if (jobId === undefined) return undefined;
  return (
    stores.roborevJobs?.getVisibleJobs().find((job) => job.id === jobId) ??
    stores.roborevReview?.getSelectedJob()
  );
}

export interface ReviewStores {
  roborevDaemon: DaemonStore;
  roborevJobs: JobsStore;
  roborevReview: ReviewStore;
  roborevLog: LogStore;
  getCapabilities: () => SessionCapabilities;
  dispose: () => void;
}

export interface ReviewStoreOptions {
  daemonStatus?: DaemonStoreOptions["getStatus"];
  jobsApi?: JobsStoreOptions["api"];
  reviewApi?: NativeReviewStoreOptions["api"];
  navigate: (jobId?: number) => void;
  getCapabilities: () => SessionCapabilities;
  onError?: (message: string) => void;
  daemonInitiallyAvailable?: boolean;
}

export function createReviewStores(options: ReviewStoreOptions): ReviewStores {
  const workflow = createRoborevWorkflow();
  const owner = makeRoborevOwner("native-reviews");
  const shared = {
    workflow,
    ...(options.onError !== undefined && { onError: options.onError }),
  };

  const roborevDaemon = createDaemonStore({
    ...(options.daemonStatus !== undefined && {
      getStatus: options.daemonStatus,
    }),
    initiallyAvailable: options.daemonInitiallyAvailable,
  });
  const roborevJobs = createJobsStore({
    ...(options.jobsApi !== undefined && { api: options.jobsApi }),
    owner,
    navigate: options.navigate,
    ...shared,
  });
  const roborevReview = createReviewStore({
    ...(options.reviewApi !== undefined && { api: options.reviewApi }),
    owner,
    refreshJobs: roborevJobs.loadJobs,
    ...shared,
  });
  const roborevLog = createLogStore({
    baseUrl: appPath("/"),
    ...shared,
  });

  return {
    roborevDaemon,
    roborevJobs,
    roborevReview,
    roborevLog,
    getCapabilities: options.getCapabilities,
    dispose: () => {
      roborevJobs.dispose();
      roborevReview.dispose();
      roborevLog.dispose();
      workflow.dispose();
    },
  };
}
