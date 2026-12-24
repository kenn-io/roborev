// True inside a host app that drives the theme, such as a desktop app whose
// tab already names this one. kit-ui documents the global; it exports no test.
export function inHostTab(): boolean {
  const host = globalThis as {
    __KIT_UI_HOST_THEME_CHOICE__?: { subscribe?: unknown };
  };
  return typeof host.__KIT_UI_HOST_THEME_CHOICE__?.subscribe === "function";
}
