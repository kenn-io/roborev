package goalreview

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/kata"
)

func TestFindingThreadSnapshot(t *testing.T) {
	root := kata.FindingRoot{Position: 0, State: "complete", UID: "root", Body: "finding", Replies: []kata.FindingReply{{UID: "b", Body: "refutation", Kind: "refute", CreatedAt: time.Unix(2, 0)}, {UID: "a", Body: "confirmation", Kind: "confirm", CreatedAt: time.Unix(1, 0)}}}
	analysis := kata.ThreadAnalysis{Roots: []kata.FindingRoot{root, {Position: 1, State: "complete", Body: "sibling"}}, GeneralComments: []kata.FindingReply{{Body: "unrelated"}}}
	thread, err := NewFindingThread("reviews#abc", "issue", 1, analysis)
	require.NoError(t, err)
	assert.Equal(t, "a", thread.Root.Replies[0].UID)
	snapshot := Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []Artifact{{Kind: "spec", Path: "spec.md", Content: "Spec"}}}
	frozen := snapshot.WithFindingThread(thread)
	assert.NotEqual(t, snapshot.ID(), frozen.ID())
	assert.NotEqual(t, snapshot.WatchID([]string{"goal"}), frozen.WatchID([]string{"goal"}))
	parsed, err := ParseSnapshot(BuildPrompt(frozen))
	require.NoError(t, err)
	assert.Equal(t, frozen.ID(), parsed.ID())
	assert.NotContains(t, BuildPrompt(frozen), "unrelated")
	assert.NotContains(t, BuildPrompt(frozen), "sibling")
	thread.Root.Replies[0].Body = "edited"
	assert.NotEqual(t, frozen.ID(), snapshot.WithFindingThread(thread).ID())
	assert.Equal(t, "confirmation", frozen.Finding.Root.Replies[0].Body)
	thread.Truncated = true
	assert.Contains(t, BuildPrompt(snapshot.WithFindingThread(thread)), "truncated comment list")
	_, err = NewFindingThread("reviews#abc", "issue", 3, analysis)
	require.Error(t, err)
	analysis.Truncated = true
	_, err = NewFindingThread("reviews#abc", "issue", 3, analysis)
	require.ErrorContains(t, err, "truncated")
	analysis.Roots[0].State = "ambiguous"
	_, err = NewFindingThread("reviews#abc", "issue", 1, analysis)
	require.Error(t, err)
}

func TestParseFindingRef(t *testing.T) {
	ref, n, err := ParseFindingRef("reviews#abc/2")
	require.NoError(t, err)
	assert.Equal(t, "reviews#abc", ref)
	assert.Equal(t, 2, n)
	ref, n, err = ParseFindingRef("my team/app#abc/1")
	require.NoError(t, err)
	assert.Equal(t, "my team/app#abc", ref)
	assert.Equal(t, 1, n)
	for _, input := range []string{"abc/1", "#abc/1", "  \t#abc/1", "reviews#/1", "reviews#abc#def/1", "reviews#abc/0", "reviews#abc/-1", "reviews#abc/01", "reviews#abc/1/2"} {
		_, _, err := ParseFindingRef(input)
		assert.Error(t, err, input)
	}
}

func TestFindingThreadDecodedRefutation(t *testing.T) {
	evidence := "Synthetic evidence retaining all whitespace.  \n"
	reason := kata.RefuteReasonSpurious
	body, err := kata.EncodeRefuteReason("refute", evidence, &reason)
	require.NoError(t, err)
	replies := []kata.FindingReply{{UID: "a", Kind: "refute", Body: body, Reason: reason, ReasonState: kata.ReasonStateExplicit, Evidence: evidence}, {UID: "b", Kind: "refute", Body: "invalid marker and content", ReasonState: kata.ReasonStateInvalid}}
	analysis := kata.ThreadAnalysis{Roots: []kata.FindingRoot{{State: "complete", Replies: replies}}}
	thread, err := NewFindingThread("reviews#abc", "issue", 1, analysis)
	require.NoError(t, err)
	assert.Equal(t, evidence, thread.Root.Replies[0].Body)
	assert.Empty(t, thread.Root.Replies[0].Evidence)
	assert.Equal(t, reason, thread.Root.Replies[0].Reason)
	assert.Equal(t, "invalid marker and content", thread.Root.Replies[1].Body)
	assert.Equal(t, body, analysis.Roots[0].Replies[0].Body)
}
