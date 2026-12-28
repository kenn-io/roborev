package prompt

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
)

func TestBuildGenericCommitPromptWithCommitMetadata(t *testing.T) {
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	prompt := BuildFixCommit(metadata, "", "")

	assert.Contains(t, prompt, "## Commit Metadata")
	assert.Contains(t, prompt, "Use this commit author: `Fix Author <fix-author@example.com>`")
	assert.Contains(t, prompt, "Co-authored-by: Reviewer One <one@example.com>")
}
