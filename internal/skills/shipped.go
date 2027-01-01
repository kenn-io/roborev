package skills

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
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

// shippedFiles holds the SHA-256 of every skill file that roborev has written,
// in any release, for any agent and transport. go generate adds the current
// files. Keep old lines: they let an update replace older files that nobody
// edited.
//
//go:embed shipped_files.sha256
var shippedFiles string

var shippedFileSet = sync.OnceValue(func() map[string]bool {
	set := make(map[string]bool)
	for sum := range strings.Lines(shippedFiles) {
		set[strings.TrimSpace(sum)] = true
	}
	return set
})

func fileSum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// shipped reports whether roborev itself wrote this content, so it can be
// replaced without losing anybody's edits.
func shipped(content []byte) bool { return shippedFileSet()[fileSum(content)] }

// currentFileSums returns the sums of the skill files that this version can
// write, reading the sources from skillRoot.
func currentFileSums(skillRoot fs.FS) (map[string]bool, error) {
	sums := make(map[string]bool)
	add := func(content []byte) {
		sums[fileSum(content)] = true
		sums[fileSum(renderMCPSkill(content))] = true
	}
	for _, spec := range supportedAgents {
		spec.embedFS = skillRoot
		skills, err := embeddedSkillsForAgent(spec)
		if err != nil {
			return nil, err
		}
		for _, skill := range skills {
			add(skill.Content)
			if skill.OpenAIYAML != nil {
				sums[fileSum(skill.OpenAIYAML)] = true
			}
			if spec.agent == AgentCodex {
				// Agents that share a directory get one of these two.
				add(sharedSkill(skill.DirName, skill.Content, false))
				add(sharedSkill(skill.DirName, skill.Content, true))
			}
		}
	}
	return sums, nil
}

// WriteShippedFiles adds the current skill files to the list under skillRoot.
func WriteShippedFiles(skillRoot string) error {
	sums, err := currentFileSums(os.DirFS(skillRoot))
	if err != nil {
		return err
	}
	maps.Copy(sums, shippedFileSet())
	var out bytes.Buffer
	for _, sum := range slices.Sorted(maps.Keys(sums)) {
		fmt.Fprintln(&out, sum)
	}
	return os.WriteFile(filepath.Join(skillRoot, shippedFilesName), out.Bytes(), 0o644)
}
