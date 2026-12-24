import type { SelectDropdownOption } from "@kenn-io/kit-ui";

// Keeps the current value selectable even when the list lacks it, so the
// dropdown never shows a different choice than the one in effect.
export function withCurrent(
  options: SelectDropdownOption[],
  current: string,
): SelectDropdownOption[] {
  if (options.some((option) => option.value === current)) return options;
  return [...options, { value: current, label: current }];
}
