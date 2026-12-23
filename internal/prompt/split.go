package prompt

import (
	"fmt"
	"strings"

	"github.com/sourcegraph/go-diff/diff"
)

const (
	diffFenceOpen  = "```diff\n"
	diffFenceClose = "```"
	diffFileHeader = "diff --git "
)

func diffBlock(text string) (before, body, after string) {
	open := strings.LastIndex(text, "\n"+diffFenceOpen)
	if open < 0 {
		return "", "", ""
	}
	bodyStart := open + 1 + len(diffFenceOpen)
	bodyLen := strings.Index(text[bodyStart:], "\n"+diffFenceClose)
	if bodyLen < 0 {
		return "", "", ""
	}
	body = text[bodyStart : bodyStart+bodyLen+1]
	return text[:open+1], body, text[bodyStart+len(body):]
}

// DiffPromptFiles lists the paths in the inline diff of a review prompt.
func DiffPromptFiles(text string) []string {
	_, body, _ := diffBlock(text)
	files, err := diff.ParseMultiFileDiff([]byte(body))
	if err != nil {
		return nil
	}
	var paths []string
	for _, file := range files {
		name := strings.TrimPrefix(file.NewName, "b/")
		if name == "/dev/null" || name == "" {
			name = strings.TrimPrefix(file.OrigName, "a/")
		}
		if name != "" && name != "/dev/null" {
			paths = append(paths, name)
		}
	}
	return paths
}

// SplitDiffPrompt splits a complete review prompt into two prompts that each
// carry part of its diff, divided at file boundaries into halves of about
// equal size. Everything outside the diff, from the instructions to the pull
// request description, is kept in both. Every file's diff lands in exactly one
// part, so the two parts together review the whole change. Each part says it
// holds only some of the change's files so the reviewer does not report the
// rest as missing. ok is false when the prompt has no inline diff or its diff
// touches a single file.
//
// The diff is the last fenced diff block in the prompt, as review prompts
// render it after every other section. A git diff line never starts with a
// fence, so the block ends at the first fence line after it opens.
func SplitDiffPrompt(text string) (parts [2]string, ok bool) {
	before, body, after := diffBlock(text)
	files := splitDiffFiles(body)
	if len(files) < 2 {
		return parts, false
	}

	// Cut at the file boundary that leaves the two parts closest in size.
	half, size, best := 0, 0, len(body)
	for i, file := range files[:len(files)-1] {
		size += len(file)
		if gap := abs(len(body) - 2*size); gap < best {
			half, best = i+1, gap
		}
	}
	// A part split again replaces its note rather than stacking a second one.
	if i := strings.LastIndex(before, partNotePrefix); i >= 0 &&
		strings.HasSuffix(before, partNoteSuffix) &&
		!strings.Contains(before[i:len(before)-len(partNoteSuffix)], "\n") {
		before = before[:i]
	}
	for i, group := range [][]string{files[:half], files[half:]} {
		note := fmt.Sprintf(partNotePrefix+"the diff below holds %d of its changed files. "+
			"The other files are reviewed separately with the same instructions. Review only the files below, "+
			"and do not report the other files as missing"+partNoteSuffix, len(group))
		parts[i] = before + note + diffFenceOpen + strings.Join(group, "") + after
	}
	return parts, true
}

const (
	partNotePrefix = "This review covers only part of the change: "
	partNoteSuffix = ".\n\n"
)

// splitDiffFiles splits a git diff into one section per file. Text before the
// first file header stays with the first section.
func splitDiffFiles(diff string) []string {
	var files []string
	start := 0
	for offset := 0; offset < len(diff); {
		end := strings.IndexByte(diff[offset:], '\n')
		next := len(diff)
		if end >= 0 {
			next = offset + end + 1
		}
		if offset > start && strings.HasPrefix(diff[offset:], diffFileHeader) {
			files = append(files, diff[start:offset])
			start = offset
		}
		offset = next
	}
	if start < len(diff) {
		files = append(files, diff[start:])
	}
	return files
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
