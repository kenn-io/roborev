import { getThemeName, initTheme } from "@kenn-io/kit-ui";
import { expect, it } from "vitest";

it("uses the default theme when its saved name is empty", () => {
  localStorage.setItem("roborev-theme-name", "");
  initTheme({ storageKey: "roborev-theme" });
  expect(getThemeName()).toBeNull();
});
