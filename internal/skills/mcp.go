package skills

import (
	"bytes"
	"embed"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed mcp/*.md
var mcpInstructions embed.FS

const mcpModeMarker = "<!-- roborev transport: mcp -->"

func installedMCPMode(skillsDir string, skills []embeddedSkill) bool {
	managed := slices.DeleteFunc(slices.Clone(skills), func(s embeddedSkill) bool {
		path := skillInstallPath(skillsDir, s.DirName)
		_, err := os.Stat(path)
		return err != nil || bytes.Equal(s.Content, renderMCPSkill(s.Content)) || customized(filepath.Dir(path), s)
	})
	if len(managed) > 0 {
		skills = managed
	}
	return slices.ContainsFunc(skills, func(s embeddedSkill) bool { return hasMCPMarker(skillInstallPath(skillsDir, s.DirName)) })
}

func hasMCPMarker(path string) bool {
	content, err := os.ReadFile(path)
	return err == nil && bytes.Contains(content, []byte(mcpModeMarker))
}

func renderMCPSkill(content []byte) []byte {
	name, _ := parseFrontmatter(content)
	text := string(content)
	if body, err := mcpInstructions.ReadFile("mcp/" + name + ".md"); err == nil {
		// Preserve invocation and scope policy; replace CLI-specific execution steps.
		cut := strings.Index(text, "## Instructions")
		if important := strings.Index(text, "## IMPORTANT"); important >= 0 {
			cut = important
		}
		if cut >= 0 {
			text = text[:cut]
		}
		if start := strings.Index(text, "## Sandbox access"); start >= 0 {
			end := strings.Index(text[start+3:], "\n## ")
			if end < 0 {
				text = text[:start]
			} else {
				text = text[:start] + text[start+3+end+1:]
			}
		}
		return []byte(text + "\n" + mcpModeMarker + "\n\n" + string(body))
	}
	return content
}
