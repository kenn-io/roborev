package main

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/kata"
)

func TestPrintGoalAttachments(t *testing.T) {
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&output)
	printGoalAttachments(cmd, daemon.GoalAttachmentsResponse{Digest: "digest", Preview: daemon.GoalAttachmentsPreview{Project: "project", Issue: "abcd", Artifacts: []daemon.GoalAttachmentPreview{{Kind: "spec", Attachment: kata.Attachment{Name: "spec.md", IssueUID: "uid", ID: "id", Version: "v1"}}, {Kind: "plan", Attachment: kata.Attachment{Name: "plan.md", Version: "v2"}}}, Agent: "pi\x1b[31m", SnapshotDir: ".roborev"}})
	assert.Contains(t, output.String(), "project#abcd (uid)")
	assert.Contains(t, output.String(), "spec  spec.md")
	assert.Contains(t, output.String(), "plan  plan.md")
	assert.Contains(t, output.String(), "--confirm-attachments digest")
	assert.NotContains(t, output.String(), "\x1b")
}

func TestValidateAttachmentOptions(t *testing.T) {
	cmd := &cobra.Command{}
	for _, name := range []string{"plan-attachment", "spec", "plan", "future-selector", "agent", "local"} {
		cmd.Flags().String(name, "", "")
	}
	assert.NoError(t, validateAttachmentOptions(cmd, "issue", "spec", ""))
	assert.Error(t, validateAttachmentOptions(cmd, "", "spec", ""))
	assert.NoError(t, cmd.Flags().Set("local", "false"))
	assert.ErrorContains(t, validateAttachmentOptions(cmd, "issue", "spec", ""), "--local")
	cmd.Flags().Lookup("local").Changed = false
	assert.NoError(t, cmd.Flags().Set("plan-attachment", ""))
	assert.Error(t, validateAttachmentOptions(cmd, "issue", "spec", ""))
	assert.NoError(t, cmd.Flags().Set("spec", "file.md"))
	assert.Error(t, validateAttachmentOptions(cmd, "issue", "spec", "plan"))
	other := &cobra.Command{}
	other.Flags().String("future-selector", "", "")
	assert.NoError(t, other.Flags().Set("future-selector", "value"))
	assert.ErrorContains(t, validateAttachmentOptions(other, "issue", "spec", ""), "--future-selector")
	allowed := &cobra.Command{}
	allowed.Flags().String("agent", "", "")
	assert.NoError(t, allowed.Flags().Set("agent", "pi"))
	assert.NoError(t, validateAttachmentOptions(allowed, "issue", "spec", ""))
	parent := &cobra.Command{}
	parent.PersistentFlags().String("global", "", "")
	child := &cobra.Command{}
	parent.AddCommand(child)
	assert.NoError(t, parent.PersistentFlags().Set("global", "value"))
	assert.NoError(t, validateAttachmentOptions(child, "issue", "spec", ""))
}
