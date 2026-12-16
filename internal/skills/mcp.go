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

// installedMCPMode reports whether any skill RoboRev manages carries the MCP
// marker, ignoring customized skills, which keep whatever mode they had.
func installedMCPMode(skillsDir string, skills []embeddedSkill) bool {
	return slices.ContainsFunc(skills, func(s embeddedSkill) bool {
		content, err := os.ReadFile(skillInstallPath(skillsDir, s.DirName))
		return err == nil && bytes.Contains(content, []byte(mcpModeMarker)) && !customized(filepath.Join(skillsDir, s.DirName), s)
	})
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
