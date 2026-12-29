package provenance

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAuthorAgents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    []string
	}{
		{name: "no trailers", message: "fix: handle empty input\n\nWritten with claude."},
		{name: "claude", message: "body\n\nCo-Authored-By: Claude Opus <noreply@anthropic.com>\n", want: []string{"claude-code"}},
		{name: "codex noreply", message: "Co-authored-by: Codex <noreply@openai.com>", want: []string{"codex"}},
		{name: "breaking change", message: "BREAKING CHANGE: incompatible API\nCo-authored-by: Codex <codex@openai.com>", want: []string{"codex"}},
		{name: "codex mailbox and CRLF", message: "Co-authored-by: Codex <codex@openai.com>\r\n", want: []string{"codex"}},
		{name: "antigravity", message: "Co-authored-by: Antigravity <noreply@google.com>", want: []string{"gemini"}},
		{name: "cursor", message: "Co-authored-by: Cursor <cursoragent@cursor.com>", want: []string{"cursor"}},
		{name: "copilot address case", message: "Co-authored-by: Copilot <223556219+Copilot@users.noreply.github.com>", want: []string{"copilot"}},
		{name: "droid", message: "Co-authored-by: factory-droid[bot] <138933559+factory-droid[bot]@users.noreply.github.com>", want: []string{"droid"}},
		{name: "person at a vendor", message: "Co-authored-by: Claude Example <claude@anthropic.com>"},
		{name: "address outside a trailer", message: "Mail noreply@anthropic.com for help"},
		{name: "session trailer", message: "Agent-Session: claude:0123abcd", want: []string{"claude-code"}},
		{name: "unknown session CLI", message: "Agent-Session: other:0123abcd"},
		{name: "example in body", message: "Co-authored-by: Codex <codex@openai.com>\nThis is an example."},
		{name: "example after prose", message: "Use this format\nAgent-Session: claude:0123abcd"},
		{name: "example before trailers", message: "Agent-Session: claude:0123abcd\r\n\r\nSigned-off-by: A <a@example.com>\r\nCo-authored-by: Codex <codex@openai.com>\r\n", want: []string{"codex"}},
		{
			name: "several agents once each",
			message: "Co-authored-by: Codex <codex@openai.com>\nCo-authored-by: Claude <noreply@anthropic.com>\n" +
				"Agent-Session: codex:0123abcd\n",
			want: []string{"claude-code", "codex"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AuthorAgents(tc.message))
		})
	}
}
