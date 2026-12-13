import { describe, expect, it } from "vitest";
import { withPath } from "./with-path";

describe("withPath", () => {
  it("keeps a message that already names the full path", () => {
    expect(withPath("/src/app", "/src/app is not inside a Git checkout")).toBe(
      "/src/app is not inside a Git checkout",
    );
  });

  it("names a relative path even when its text appears in the message", () => {
    expect(withPath("a", "Enter the full path to a checkout")).toBe(
      "a: Enter the full path to a checkout",
    );
  });
});
