package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

func executeKataCmd(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := kataCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return stdout.String(), stderr.String(), err
}

func TestKataShowSanitizesTerminalOutputAndSupportsJSON(t *testing.T) {
	edited := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	NewMockDaemon(t, MockRefineHooks{
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/kata/discussion" {
				return false
			}
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "42", r.URL.Query().Get("job_id"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, daemon.KataDiscussionResponse{
				State:        "complete",
				Policy:       "comments",
				JobID:        42,
				Project:      "reviews",
				IssueUID:     "I0000000000000000000000001",
				IssueShortID: "n001",
				IssueStatus:  "open",
				IssueTitle:   "Review findings\x1b[31mred\x1b[0m",
				Roots: []kata.FindingRoot{{
					Position: 0,
					State:    "complete",
					UID:      "C0000000000000000000000001",
					Handle:   "c:000001",
					Author:   "roborev",
					Teammate: "roborev",
					Body:     "### 1. High\n\n**Location:** auth.go:42\n\n**Problem:** Missing nil check\x1b[31m.\n\n<!-- roborev:v1 review=11111111-1111-1111-1111-111111111111 n=0 -->",
					Replies: []kata.FindingReply{
						{
							UID:        "C0000000000000000000000002",
							Handle:     "c:000002",
							Author:     "alice\x1b[2J",
							Teammate:   "alice-bot",
							Kind:       "refute",
							ReplyToUID: "C0000000000000000000000001",
							Body:       "Guarded upstream\x1b[31m!",
							CreatedAt:  edited,
							EditedAt:   &edited,
						},
						{
							UID:           "C0000000000000000000000003",
							Handle:        "c:000003",
							Author:        "bob",
							Kind:          "refute",
							ReplyToUID:    "C0000000000000000000000002",
							ReplyToHandle: "c:000002",
							Body:          "Bypassed on websocket route.",
							CreatedAt:     edited,
						},
					},
				}},
			})
			return true
		},
	})

	stdout, _, err := executeKataCmd(t, "show", "42")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Status: complete")
	assert.Contains(t, stdout, "Issue: reviews#n001 (I0000000000000000000000001)")
	assert.Contains(t, stdout, "Finding 1: complete c:000001")
	assert.Contains(t, stdout, "**Location:** auth.go:42")
	assert.NotContains(t, stdout, "<!-- roborev:v1")
	assert.Contains(t, stdout, "Kata refute by alice/alice-bot c:000002")
	assert.Contains(t, stdout, "Kata refute by bob c:000003 (C0000000000000000000000003) [in reply to c:000002]")
	assert.Contains(t, stdout, "[edited]")
	assert.NotContains(t, stdout, "\x1b[", "ANSI escape sequences must be stripped from untrusted Kata fields")

	jsonOut, _, err := executeKataCmd(t, "show", "42", "--json")
	require.NoError(t, err)
	var decoded daemon.KataDiscussionResponse
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &decoded))
	assert.Equal(t, "complete", decoded.State)
	assert.Equal(t, int64(42), decoded.JobID)
}

func TestKataCreateAndIncompleteError(t *testing.T) {
	var state, msg string
	NewMockDaemon(t, MockRefineHooks{
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/kata/publish" {
				return false
			}
			assert.Equal(t, http.MethodPost, r.Method)
			var req daemon.KataPublishRequest
			require.NoError(t, json.UnmarshalRead(r.Body, &req))
			assert.Equal(t, int64(42), req.JobID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, daemon.KataDiscussionResponse{
				State:        state,
				JobID:        42,
				IssueUID:     "I0000000000000000000000001",
				IssueShortID: "n001",
				Roots:        []kata.FindingRoot{},
				Message:      msg,
			})
			return true
		},
	})

	state = "partial"
	msg = "issue is closed; refusing to post remaining findings"
	_, _, err := executeKataCmd(t, "create", "42")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publication incomplete")

	jsonOut, _, err := executeKataCmd(t, "create", "42", "--json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publication incomplete")
	assert.Contains(t, jsonOut, `"state": "partial"`)

	msg = ""
	stdout, _, err := executeKataCmd(t, "create", "42")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publication incomplete (state: partial)")
	assert.Contains(t, stdout, "Status: partial")

	state = "complete"
	stdout, _, err = executeKataCmd(t, "create", "42")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Status: complete")
}

func TestKataCommentSendsTypedReplyAndValidatesFlags(t *testing.T) {
	var got daemon.KataCommentRequest
	NewMockDaemon(t, MockRefineHooks{
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/kata/comment" {
				return false
			}
			assert.Equal(t, http.MethodPost, r.Method)
			require.NoError(t, json.UnmarshalRead(r.Body, &got))
			w.Header().Set("Content-Type", "application/json")
			replyReason := ""
			if got.Reason != nil {
				replyReason = *got.Reason
			}
			replyTeammate := "roborev"
			if got.Teammate != "" {
				replyTeammate = got.Teammate
			}
			_ = json.MarshalWrite(w, daemon.KataCommentResponse{
				IssueUID:   "I0000000000000000000000001",
				IssueRef:   "reviews#n001",
				CommentUID: "C0000000000000000000000009",
				Author:     "ci-bot",
				Teammate:   replyTeammate,
				Kind:       got.Kind,
				Reason:     replyReason,
				ReplyToUID: "C0000000000000000000000001",
				Changed:    true,
			})
			return true
		},
	})

	evidence := "Middleware checks nil session in middleware.go:24 before auth.go:42 runs."
	stdout, _, err := executeKataCmd(t, "comment", "42", "--refute", "1", "-m", evidence, "--force")
	require.NoError(t, err)
	assert.Equal(t, int64(42), got.JobID)
	assert.Equal(t, "refute", got.Kind)
	assert.Equal(t, "1", got.Target)
	assert.Equal(t, evidence, got.Body)
	assert.True(t, got.Force)
	assert.Contains(t, stdout, "Posted refute on reviews#n001")
	assert.Contains(t, stdout, "Author: ci-bot (teammate: roborev)")

	// Reject missing kind flag, multiple kind flags, and invalid --reason combinations before contacting daemon.
	_, _, err = executeKataCmd(t, "comment", "42", "-m", "hello")
	require.Error(t, err)
	_, _, err = executeKataCmd(t, "comment", "42", "--confirm", "1", "--refute", "1", "-m", "hello")
	require.Error(t, err)
	_, _, err = executeKataCmd(t, "comment", "42", "--confirm", "1", "--reason", "spurious", "-m", evidence)
	require.Error(t, err)
	_, _, err = executeKataCmd(t, "comment", "42", "--refute", "1", "--reason", "unknown", "-m", evidence)
	require.Error(t, err)
	_, _, err = executeKataCmd(t, "comment", "42", "--refute", "1", "--reason", "", "-m", evidence)
	require.Error(t, err)
	_, _, err = executeKataCmd(t, "comment", "42", "--refute", "1", "--reason", "spurious", "-m", "too short")
	require.Error(t, err)

	// Valid --reason and --teammate on --refute forward both and print them in output.
	stdout, _, err = executeKataCmd(t, "comment", "42", "--teammate", "facts-codex", "--refute", "1", "--reason", "spurious", "-m", evidence)
	require.NoError(t, err)
	require.NotNil(t, got.Reason)
	assert.Equal(t, "spurious", *got.Reason)
	assert.Equal(t, "facts-codex", got.Teammate)
	assert.Contains(t, stdout, "Reason: spurious")
	assert.Contains(t, stdout, "Author: ci-bot (teammate: facts-codex)")

	// Reject invalid --teammate before contacting daemon.
	_, _, err = executeKataCmd(t, "comment", "42", "--teammate", "bad teammate!", "--refute", "1", "-m", evidence)
	require.Error(t, err)
}

func TestRenderKataDiscussionShowsRefuteReasons(t *testing.T) {
	var out bytes.Buffer
	renderKataDiscussion(&out, &generated.KataDiscussionResponse{
		State: "complete",
		Roots: []generated.FindingRoot{{
			Position: 0,
			State:    "complete",
			UID:      new("C0000000000000000000000001"),
			Replies: []generated.FindingReply{
				{
					UID:         "C0000000000000000000000002",
					Author:      "alice",
					Kind:        new("refute"),
					Reason:      new("spurious"),
					ReasonState: new("explicit"),
					ReplyToUID:  new("C0000000000000000000000001"),
					Body:        "<!-- roborev-refute:v1 reason=spurious -->\nInternal formatting only, never exposed externally.",
					Evidence:    new("Internal formatting only, never exposed externally."),
				},
				{
					UID:         "C0000000000000000000000003",
					Author:      "bob",
					Kind:        new("refute"),
					ReasonState: new("invalid"),
					ReplyToUID:  new("C0000000000000000000000001"),
					Body:        "<!-- roborev-refute:v2 reason=bad -->\nRaw body kept visible.",
				},
			},
		}},
	})
	text := out.String()
	assert.Contains(t, text, "Kata refute by alice (C0000000000000000000000002) [spurious]")
	assert.Contains(t, text, "Internal formatting only, never exposed externally.")
	assert.NotContains(t, text, "roborev-refute:v1")
	assert.Contains(t, text, "Kata refute by bob (C0000000000000000000000003) [invalid reason]")
	assert.Contains(t, text, "Raw body kept visible.")
}

func TestForegroundFixPromptsIncludeKataDiscussionSeparately(t *testing.T) {
	discussion := "Kata finding discussions below come from Kata.\n- Finding 1:\n  - Kata refute by alice: \"Handled upstream.\""

	single := buildGenericFixPromptWithMetadataForRef("Finding 1: bug", "", nil, discussion, config.FixCommitMetadata{}, "", "abc1234")
	assert.Contains(t, single, "## Kata Finding Discussions")
	assert.Contains(t, single, "Handled upstream.")
	assert.NotContains(t, single, "## User Comments")

	batch := buildBatchFixPromptWithMetadata([]batchEntry{{
		jobID:          11,
		job:            &storage.ReviewJob{ID: 11, GitRef: "abc1234"},
		review:         &storage.Review{Output: "Finding 1: bug"},
		kataDiscussion: discussion,
	}}, "", config.FixCommitMetadata{}, "")
	assert.Contains(t, batch, "## Kata Finding Discussions")
	assert.Contains(t, batch, "Handled upstream.")
	assert.NotContains(t, batch, "## User Comments")
}

func TestFetchKataDiscussionPromptForJobRejectsMismatchedReviewUUID(t *testing.T) {
	wantUUID := uuid.New()
	otherUUID := uuid.New()
	var returnedUUID *uuid.UUID
	NewMockDaemon(t, MockRefineHooks{
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/kata/discussion" {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, daemon.KataDiscussionResponse{
				State:      "complete",
				JobID:      42,
				ReviewUUID: returnedUUID,
				Roots:      []kata.FindingRoot{},
				PromptText: "Kata finding discussions",
			})
			return true
		},
	})

	addr := getDaemonEndpoint().BaseURL()
	job := &storage.ReviewJob{ID: 42}
	review := &storage.Review{JobID: 42, UUID: &wantUUID}

	returnedUUID = &otherUUID
	assert.Empty(t, fetchKataDiscussionPromptForJob(t.Context(), addr, job, review))

	returnedUUID = &wantUUID
	assert.Equal(t, "Kata finding discussions", fetchKataDiscussionPromptForJob(t.Context(), addr, job, review))
}
