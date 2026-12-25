import { describe, expect, it } from "vitest";
import {
  parseCostUsd,
  parseTokenUsage,
  tokenUsageDetail,
  tokenUsageStats,
} from "./roborev-usage";

describe("parseTokenUsage", () => {
  it("reads the fields a session usage blob reports", () => {
    const usage = parseTokenUsage(
      JSON.stringify({
        input_tokens: 231582,
        cached_input_tokens: 189952,
        total_output_tokens: 2542,
        peak_context_tokens: 47248,
        cost_usd: 0.347212,
        has_cost: true,
      }),
    );

    expect(usage).toEqual({
      inputTokens: 231582,
      cachedInputTokens: 189952,
      outputTokens: 2542,
      peakContextTokens: 47248,
      costUsd: 0.347212,
    });
  });

  it("returns null for missing, unparseable, and empty blobs", () => {
    expect(parseTokenUsage(undefined)).toBeNull();
    expect(parseTokenUsage("")).toBeNull();
    expect(parseTokenUsage("12k tokens")).toBeNull();
    expect(parseTokenUsage("null")).toBeNull();
    expect(parseTokenUsage("{}")).toBeNull();
    expect(parseTokenUsage(JSON.stringify({ session_id: "abc" }))).toBeNull();
  });

  it("ignores cost when the blob reports no cost data", () => {
    const usage = parseTokenUsage(
      JSON.stringify({
        total_output_tokens: 100,
        cost_usd: 5,
        has_cost: false,
      }),
    );
    expect(usage).toEqual({
      inputTokens: null,
      cachedInputTokens: null,
      outputTokens: 100,
      peakContextTokens: null,
      costUsd: null,
    });
  });
});

describe("parseCostUsd", () => {
  it("extracts priced cost and stays null otherwise", () => {
    expect(
      parseCostUsd(JSON.stringify({ cost_usd: 0.42, has_cost: true })),
    ).toBe(0.42);
    expect(
      parseCostUsd(JSON.stringify({ cost_usd: 0.42, has_cost: false })),
    ).toBeNull();
    expect(
      parseCostUsd(JSON.stringify({ cost_usd: "0.42", has_cost: true })),
    ).toBeNull();
    expect(parseCostUsd(undefined)).toBeNull();
  });
});

describe("tokenUsageStats", () => {
  it("emits only the stats the blob reported", () => {
    const usage = parseTokenUsage(
      JSON.stringify({ total_output_tokens: 2542, peak_context_tokens: 47248 }),
    );
    expect(usage).not.toBeNull();
    expect(tokenUsageStats(usage!)).toEqual([
      { label: "out", value: "2.5K" },
      { label: "peak", value: "47.2K" },
    ]);
  });

  it("writes a count that rounds up to a million as 1M", () => {
    const usage = parseTokenUsage(JSON.stringify({ input_tokens: 999_999 }));
    expect(tokenUsageStats(usage!)).toEqual([{ label: "in", value: "1M" }]);
  });
});

describe("tokenUsageDetail", () => {
  it("keeps full precision for the hover text", () => {
    const usage = parseTokenUsage(
      JSON.stringify({
        input_tokens: 231582,
        cached_input_tokens: 189952,
        total_output_tokens: 2542,
        peak_context_tokens: 47248,
        cost_usd: 0.347212,
        has_cost: true,
      }),
    );
    expect(tokenUsageDetail(usage!)).toBe(
      "input 231,582 · cached input 189,952 · output 2,542 · peak context 47,248 · cost $0.347212",
    );
  });

  it("does not show a sub-cent cost as free in the compact stats", () => {
    const usage = parseTokenUsage(
      JSON.stringify({ cost_usd: 0.003, has_cost: true }),
    );
    expect(tokenUsageStats(usage!)).toEqual([
      { label: "cost", value: "<$0.01" },
    ]);
  });

  it("keeps sub-cent costs legible instead of rounding them to zero", () => {
    const usage = parseTokenUsage(
      JSON.stringify({ cost_usd: 0.000023, has_cost: true }),
    );
    expect(tokenUsageDetail(usage!)).toBe("cost $0.000023");
  });
});
