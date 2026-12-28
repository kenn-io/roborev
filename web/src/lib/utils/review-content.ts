import type { Component } from "svelte";

export type RichReviewContentComponent = Component<{
  output: string;
  loading?: boolean;
  pending?: boolean;
  emptyMessage?: string;
  copyLabel?: string;
}>;

let inFlight: Promise<RichReviewContentComponent> | undefined;

export function loadReviewContentComponent(): Promise<RichReviewContentComponent> {
  inFlight ??= import("@kenn-io/roborev-ui/review-content")
    .then((module) => module.default as RichReviewContentComponent)
    .finally(() => {
      inFlight = undefined;
    });
  return inFlight;
}
