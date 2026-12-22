package autotype

import "strings"

// CountChangedLines counts the added and removed lines in a git diff. Only
// lines inside hunks count, so a removed line that reads "-- x" is not
// mistaken for a "--- a/file" header.
func CountChangedLines(diff string) int {
	n, inHunk := 0, false
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case inHunk && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			n++
		}
	}
	return n
}
