package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

func TestPrintGoalAttachments(t *testing.T) {
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&output)
	printGoalAttachments(cmd, daemon.GoalAttachmentsResponse{Digest: "digest", Preview: daemon.GoalAttachmentsPreview{SnapshotID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Project: "project", Issue: "abcd", Artifacts: []daemon.GoalAttachmentPreview{{Kind: "spec", Attachment: kata.Attachment{Name: "spec.md", IssueUID: "uid", ID: "id", Version: "v1"}}, {Kind: "plan", Attachment: kata.Attachment{Name: "plan.md", Version: "v2"}}}, Agent: "pi", Model: "chosen\x1b[31m model", SnapshotDir: ".roborev"}})
	assert.Contains(t, output.String(), "project#abcd (uid)")
	assert.Contains(t, output.String(), "Snapshot ID: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	assert.Contains(t, output.String(), "Edits to any open issue invalidate this confirmation.")
	assert.Contains(t, output.String(), "spec  spec.md")
	assert.Contains(t, output.String(), "plan  plan.md")
	assert.Contains(t, output.String(), "--confirm-attachments digest")
	assert.NotContains(t, output.String(), "\x1b")
	assert.Contains(t, output.String(), "Sent to: pi (chosen model); provider: agent-configured default (chosen at execution); reasoning: ; backup: none")
	output.Reset()
	printGoalAttachments(cmd, daemon.GoalAttachmentsResponse{Preview: daemon.GoalAttachmentsPreview{Agent: "pi"}})
	assert.Contains(t, output.String(), "Sent to: pi (agent-configured default (chosen at execution)); provider: agent-configured default (chosen at execution); reasoning: ; backup: none")
}

func TestValidateAttachmentOptions(t *testing.T) {
	cmd := &cobra.Command{}
	for _, name := range []string{"plan-attachment", "spec", "plan", "future-selector", "agent", "local"} {
		cmd.Flags().String(name, "", "")
	}
	require.NoError(t, validateAttachmentOptions(cmd, "issue", "spec", ""))
	require.Error(t, validateAttachmentOptions(cmd, "", "spec", ""))
	require.NoError(t, cmd.Flags().Set("local", "false"))
	require.ErrorContains(t, validateAttachmentOptions(cmd, "issue", "spec", ""), "--local")
	cmd.Flags().Lookup("local").Changed = false
	require.NoError(t, cmd.Flags().Set("plan-attachment", ""))
	require.Error(t, validateAttachmentOptions(cmd, "issue", "spec", ""))
	require.NoError(t, cmd.Flags().Set("spec", "file.md"))
	require.Error(t, validateAttachmentOptions(cmd, "issue", "spec", "plan"))
	other := &cobra.Command{}
	other.Flags().String("future-selector", "", "")
	require.NoError(t, other.Flags().Set("future-selector", "value"))
	require.ErrorContains(t, validateAttachmentOptions(other, "issue", "spec", ""), "--future-selector")
	allowed := &cobra.Command{}
	allowed.Flags().String("agent", "", "")
	require.NoError(t, allowed.Flags().Set("agent", "pi"))
	require.NoError(t, validateAttachmentOptions(allowed, "issue", "spec", ""))
	parent := &cobra.Command{}
	parent.PersistentFlags().String("global", "", "")
	child := &cobra.Command{}
	parent.AddCommand(child)
	require.NoError(t, child.ParseFlags([]string{"--global=value"}))
	require.NoError(t, validateAttachmentOptions(child, "issue", "spec", ""))
}

func TestGoalAttachmentsPreviewStaleAndConfirm(t *testing.T) {
	endpoint := updateTestEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req daemon.GoalAttachmentsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Issue == "fallback" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"legacy failure"}`))
			return
		}
		if req.Issue == "error" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":400,"detail":"upgrade Kata\u001b[31m now"}`))
			return
		}
		assert.Equal(t, daemon.GoalAttachmentsRequest{RepoPath: "/synthetic", Issue: "issue", Spec: "spec", Plan: "plan", ConfirmDigest: req.ConfirmDigest}, req)
		result := daemon.GoalAttachmentsResponse{Digest: "current-digest", Preview: daemon.GoalAttachmentsPreview{Project: "project", Issue: "issue"}}
		if req.ConfirmDigest == result.Digest {
			result.Job = &storage.ReviewJob{ID: 42, Agent: "pi", GitRef: "abcdef123456"}
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Run("error detail", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		err := runGoalAttachmentsWithEndpoint(cmd, endpoint, "/synthetic", goalreview.AgentOptions{}, "error", "spec", "", "", false, false, false)
		require.Error(t, err)
		assert.Equal(t, "attachment goal review failed: upgrade Kata now", err.Error())
	})
	t.Run("error fallback", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		err := runGoalAttachmentsWithEndpoint(cmd, endpoint, "/synthetic", goalreview.AgentOptions{}, "fallback", "spec", "", "", false, false, false)
		require.ErrorContains(t, err, "attachment goal review failed: legacy failure")
	})
	for _, tc := range []struct {
		name, confirm, output string
		wantExit              bool
	}{
		{"preview", "", "--confirm-attachments current-digest", true},
		{"stale", "old-digest", "confirmation digest no longer matches", true},
		{"confirm", "current-digest", "Enqueued job 42", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&output)
			cmd.SetContext(t.Context())
			err := runGoalAttachmentsWithEndpoint(cmd, endpoint, "/synthetic", goalreview.AgentOptions{}, "issue", "spec", "plan", tc.confirm, false, false, false)
			if tc.wantExit {
				var exit *exitError
				require.ErrorAs(t, err, &exit)
				assert.Equal(t, 1, exit.code)
				assert.True(t, cmd.SilenceErrors)
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, output.String(), tc.output)
		})
	}
}
