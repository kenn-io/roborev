package autofix

import (
	"fmt"
	"slices"
	"strings"
)

// ChangedFiles returns the sorted paths that are new or differ from before.
func ChangedFiles(before, after map[string]string) []string {
	var changed []string
	for path, file := range after {
		old, ok := before[path]
		// Staging an existing edit as-is doesn't make it part of the fix.
		if !ok || old != file {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

// FormatCommitScope tells the commit prompt which changed files predate the run.
func FormatCommitScope(before map[string]string, changed []string) string {
	if len(before) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("There were already uncommitted changes before the fix run. Each file below is either newly shown by `git status` or differs on disk from before the run. Being listed doesn't mean the fix edited it:\n\n")
	for _, path := range changed {
		fmt.Fprintf(&sb, "- %q", path)
		if _, ok := before[path]; ok {
			sb.WriteString(" (already had uncommitted changes before the run; commit only the fix's edits and leave the earlier ones uncommitted)")
		}
		sb.WriteString("\n")
	}
	sb.WriteString("\nCommit only the edits you made for this fix, and leave out any you aren't sure you made. Leave all other uncommitted work as it is and out of the commit, including anything already staged.\n\n")
	return sb.String()
}
