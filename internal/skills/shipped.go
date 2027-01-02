package skills

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const shippedFilesName = "shipped_files.sha256"

// shippedFiles names every SKILL.md that roborev has written, in any release,
// for any agent and transport: its SHA-256 and its skill. go generate adds the
// current files. Keep old lines: they let an update replace older files that
// nobody edited.
//
//go:embed shipped_files.sha256
var shippedFiles string

var shippedFileSet = sync.OnceValue(func() map[string]bool {
	set := make(map[string]bool)
	for line := range strings.Lines(shippedFiles) {
		set[strings.TrimSpace(line)] = true
	}
	return set
})

func shippedLine(name string, content []byte) string {
	return fmt.Sprintf("%x  %s", sha256.Sum256(content), name)
}

// modelInvocationDisabled reports whether a skill runs only when a person asks
// for it.
func modelInvocationDisabled(content []byte) bool {
	return bytes.Contains(content, []byte("\ndisable-model-invocation: true\n"))
}

// shipped reports whether some version of roborev wrote this SKILL.md, so it
// can be replaced without losing anybody's edits. Releases have changed which
// skills agents may run on their own, so an old file can look like a current
// one where somebody changed just that. A file that differs in it counts as
// edited.
func shipped(got []byte, skill embeddedSkill) bool {
	return modelInvocationDisabled(got) == modelInvocationDisabled(skill.Content) &&
		shippedFileSet()[shippedLine(skill.DirName, got)]
}

// currentShippedLines lists the SKILL.md files that this version can write,
// reading the sources from skillRoot.
func currentShippedLines(skillRoot fs.FS) (map[string]bool, error) {
	lines := make(map[string]bool)
	add := func(name string, content []byte) {
		lines[shippedLine(name, content)] = true
		lines[shippedLine(name, renderMCPSkill(content))] = true
	}
	for _, spec := range supportedAgents {
		spec.embedFS = skillRoot
		skills, err := embeddedSkillsForAgent(spec)
		if err != nil {
			return nil, err
		}
		for _, skill := range skills {
			add(skill.DirName, skill.Content)
			if spec.agent == AgentCodex {
				// Agents that share a directory get one of these two.
				add(skill.DirName, sharedSkill(skill.DirName, skill.Content, false))
				add(skill.DirName, sharedSkill(skill.DirName, skill.Content, true))
			}
		}
	}
	return lines, nil
}

// WriteShippedFiles adds the current skill files to the list under skillRoot.
func WriteShippedFiles(skillRoot string) error {
	lines, err := currentShippedLines(os.DirFS(skillRoot))
	if err != nil {
		return err
	}
	maps.Copy(lines, shippedFileSet())
	byName := func(a, b string) int {
		_, nameA, _ := strings.Cut(a, "  ")
		_, nameB, _ := strings.Cut(b, "  ")
		if order := strings.Compare(nameA, nameB); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	}
	var out bytes.Buffer
	for _, line := range slices.SortedFunc(maps.Keys(lines), byName) {
		fmt.Fprintln(&out, line)
	}
	return os.WriteFile(filepath.Join(skillRoot, shippedFilesName), out.Bytes(), 0o644)
}
