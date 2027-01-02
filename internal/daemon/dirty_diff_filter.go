package daemon

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// filterDirtyDiffByExcludes removes unified diff sections whose target path
// matches any of patterns, mirroring git.FormatExcludeArgs pathspec rules so
// non-security members in a mixed dirty panel never see repository-excluded
// files that were captured for a security member.
func filterDirtyDiffByExcludes(diffContent string, patterns []string) string {
	if diffContent == "" || len(patterns) == 0 {
		return diffContent
	}
	sections := splitUnifiedDiffSections(diffContent)
	var b strings.Builder
	b.Grow(len(diffContent))
	for _, sec := range sections {
		if !strings.HasPrefix(sec, "diff --git ") {
			b.WriteString(sec)
			continue
		}
		if diffSectionMatchesExcludes(sec, patterns) {
			continue
		}
		b.WriteString(sec)
	}
	return b.String()
}

func splitUnifiedDiffSections(diffContent string) []string {
	const marker = "\ndiff --git "
	var sections []string
	start := 0
	for {
		idx := strings.Index(diffContent[start:], marker)
		if idx < 0 {
			sections = append(sections, diffContent[start:])
			break
		}
		end := start + idx + 1 // keep trailing newline with previous section
		sections = append(sections, diffContent[start:end])
		start = end
	}
	return sections
}

func diffSectionMatchesExcludes(sec string, patterns []string) bool {
	var oldPath, newPath string
	var isNew, isDeleted bool
	for line := range strings.SplitSeq(sec, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		switch {
		case oldPath == "" && newPath == "" && strings.HasPrefix(line, "diff --git "):
			oldPath, newPath = parseUnifiedDiffGitPaths(line)
		case strings.HasPrefix(line, "rename from "):
			oldPath = unquoteUnifiedDiffPath(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			newPath = unquoteUnifiedDiffPath(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "copy from "):
			oldPath = unquoteUnifiedDiffPath(strings.TrimPrefix(line, "copy from "))
		case strings.HasPrefix(line, "copy to "):
			newPath = unquoteUnifiedDiffPath(strings.TrimPrefix(line, "copy to "))
		case strings.HasPrefix(line, "new file mode "), line == "--- /dev/null":
			isNew = true
		case strings.HasPrefix(line, "deleted file mode "), line == "+++ /dev/null":
			isDeleted = true
		}
	}
	switch {
	case isDeleted:
		return oldPath != "" && matchesAnyExcludePattern(oldPath, patterns)
	case isNew:
		return newPath != "" && matchesAnyExcludePattern(newPath, patterns)
	case newPath != "":
		return matchesAnyExcludePattern(newPath, patterns)
	default:
		return oldPath != "" && matchesAnyExcludePattern(oldPath, patterns)
	}
}

func parseUnifiedDiffGitPaths(line string) (oldPath, newPath string) {
	rest, ok := strings.CutPrefix(line, "diff --git ")
	if !ok {
		return "", ""
	}
	var left, right string
	if strings.HasPrefix(rest, `"`) {
		end := findClosingUnifiedQuote(rest)
		if end < 0 || end+2 > len(rest) || rest[end+1] != ' ' {
			return "", ""
		}
		left, right = rest[:end+1], rest[end+2:]
	} else if idx := strings.Index(rest, " b/"); idx >= 0 {
		left, right = rest[:idx], rest[idx+1:]
	} else if idx := strings.Index(rest, ` "b/`); idx >= 0 {
		left, right = rest[:idx], rest[idx+1:]
	} else {
		var found bool
		left, right, found = strings.Cut(rest, " ")
		if !found {
			return "", ""
		}
	}
	oldPath = strings.TrimPrefix(unquoteUnifiedDiffPath(left), "a/")
	newPath = strings.TrimPrefix(unquoteUnifiedDiffPath(right), "b/")
	return oldPath, newPath
}

func findClosingUnifiedQuote(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func unquoteUnifiedDiffPath(p string) string {
	if !strings.HasPrefix(p, `"`) || !strings.HasSuffix(p, `"`) {
		return p
	}
	if u, err := strconv.Unquote(p); err == nil {
		return u
	}
	return p
}

// matchesAnyExcludePattern mirrors git.FormatExcludeArgs pathspec matching.
func matchesAnyExcludePattern(relPath string, patterns []string) bool {
	relPath = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relPath)), "./")
	relPath = strings.TrimLeft(relPath, "/")
	if relPath == "" {
		return false
	}
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		dirOnly := strings.HasSuffix(p, "/")
		p = strings.TrimRight(p, "/")
		rooted := strings.HasPrefix(p, "/")
		p = strings.TrimLeft(p, "/")
		if p == "" {
			continue
		}
		if !rooted && !strings.Contains(p, "/") {
			p = "**/" + p
		}
		if ok, _ := doublestar.Match(p+"/**", relPath); ok {
			return true
		}
		if !dirOnly {
			if ok, _ := doublestar.Match(p, relPath); ok {
				return true
			}
		}
	}
	return false
}
