import { describe, expect, it } from "vitest";
import { withPath } from "./with-path";

describe("withPath", () => {
  it("keeps a message that already names the full path", () => {
    expect(withPath("/src/app", "/src/app is not inside a Git checkout")).toBe(
      "/src/app is not inside a Git checkout",
    );
  });

  it("recognizes Windows paths with different separators", () => {
    expect(
      withPath(
        "C:/Users/example/work/app",
        "open C:\\Users\\example\\work\\app\\.roborev.toml: Access is denied",
      ),
    ).toBe(
      "open C:\\Users\\example\\work\\app\\.roborev.toml: Access is denied",
    );
    expect(
      withPath("\\\\server\\share\\app", "open //server/share/app/config"),
    ).toBe("open //server/share/app/config");
  });

  it("keeps backslashes distinct in Unix paths", () => {
    expect(withPath("/src/app", "open /src\\app/config")).toBe(
      "/src/app: open /src\\app/config",
    );
  });

  it("names a relative path even when its text appears in the message", () => {
    expect(withPath("a", "Enter the full path to a checkout")).toBe(
      "a: Enter the full path to a checkout",
    );
  });
});
