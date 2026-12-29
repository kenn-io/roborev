package provenance

import (
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agentname"
)

var (
	coAuthorLine = regexp.MustCompile(`(?i)^Co-authored-by[ \t]*:.*<([^<>]+)>[ \t]*$`)
	trailerKey   = regexp.MustCompile(`^(?:[[:alnum:]-]+[ \t]*[:=]|BREAKING CHANGE:)`)
)

// agentByCoAuthorEmail lists the fixed addresses that agents sign commits with.
// Whole domains are not matched, since a person at a vendor can be a co-author.
var agentByCoAuthorEmail = map[string]string{
	"noreply@anthropic.com":                                 "claude-code",
	"noreply@openai.com":                                    "codex",
	"codex@openai.com":                                      "codex",
	"noreply@google.com":                                    "gemini",
	"cursoragent@cursor.com":                                "cursor",
	"223556219+copilot@users.noreply.github.com":            "copilot",
	"138933559+factory-droid[bot]@users.noreply.github.com": "droid",
}

// AuthorAgents returns the canonical names of the agents that a commit message
// credits in Co-authored-by or Agent-Session trailers, sorted and without
// duplicates. Trailers are untrusted text, so use the result only to choose
// between agents the user already configured.
func AuthorAgents(message string) []string {
	var agents []string
	// Only the final trailer block credits authors. Earlier paragraphs may
	// contain examples of the same trailers.
	lines := strings.Split(strings.TrimRight(message, " \t\r\n"), "\n")
	for _, line := range slices.Backward(lines) {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue // Continuation of a trailer.
		}
		if !trailerKey.MatchString(line) {
			return nil
		}
		if m := coAuthorLine.FindStringSubmatch(line); m != nil {
			if name, ok := agentByCoAuthorEmail[strings.ToLower(strings.TrimSpace(m[1]))]; ok {
				agents = append(agents, name)
			}
			continue
		}
		if m := trailerLine.FindStringSubmatch(line); m != nil {
			value := strings.TrimSpace(m[1])
			if !trailerValue.MatchString(value) {
				continue
			}
			cli, _, _ := strings.Cut(value, ":")
			if name, ok := agentname.BuiltIn(cli); ok {
				agents = append(agents, name)
			}
		}
	}
	slices.Sort(agents)
	return slices.Compact(agents)
}
