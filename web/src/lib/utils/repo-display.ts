export function duplicateRepoNames(names: (string | undefined)[]) {
  const seen = new Set<string>();
  const duplicates = new Set<string>();
  for (const name of names) {
    if (!name) continue;
    if (seen.has(name)) duplicates.add(name);
    seen.add(name);
  }
  return duplicates;
}

export function repoDisplayName(
  name: string | undefined,
  path: string,
  duplicates: ReadonlySet<string>,
) {
  if (!name) return path;
  return duplicates.has(name) ? `${name} (${path})` : name;
}
