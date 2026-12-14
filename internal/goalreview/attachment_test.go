package goalreview

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/kata"
)

type attachmentFixture struct {
	refs    map[string]kata.Attachment
	content map[string][]byte
	calls   int
	mutate  bool
}

func (f *attachmentFixture) Binding(context.Context) (kata.Binding, error) {
	return kata.Binding{Project: "example"}, nil
}
func (f *attachmentFixture) List(context.Context, kata.ListOpts) ([]kata.Issue, error) {
	return []kata.Issue{{ShortID: "abcd", Status: "open"}}, nil
}
func (f *attachmentFixture) Show(context.Context, string) (kata.Issue, error) {
	return kata.Issue{}, errors.New("unused")
}
func (f *attachmentFixture) Create(context.Context, kata.CreateReq) (kata.CreateResult, error) {
	return kata.CreateResult{}, errors.New("unused")
}
func (f *attachmentFixture) ResolveAttachment(_ context.Context, _, id string) (kata.Attachment, error) {
	f.calls++
	a := f.refs[id]
	if f.mutate && f.calls > len(f.refs) {
		a.Version = "changed"
	}
	return a, nil
}
func (f *attachmentFixture) ReadAttachment(_ context.Context, a kata.Attachment) ([]byte, error) {
	return f.content[a.ID], nil
}
func TestCaptureAttachments(t *testing.T) {
	fixture := func() *attachmentFixture {
		return &attachmentFixture{refs: map[string]kata.Attachment{"s": {ID: "s", Name: "spec.md", Version: "v1", IssueUID: "uid", Project: "example"}, "p": {ID: "p", Name: "plan.md", Version: "v2", IssueUID: "uid", Project: "example"}}, content: map[string][]byte{"s": []byte("spec"), "p": []byte("Spec: spec.md\nplan")}}
	}
	t.Run("pinned pair and spec only", func(t *testing.T) {
		f := fixture()
		snapshot, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
		require.NoError(t, err)
		assert.Equal(t, "plan", snapshot.Stage)
		assert.Len(t, snapshot.Issues, 1)
		assert.Contains(t, BuildPrompt(snapshot), "spec.md@v1")
		parsed, err := ParseSnapshot(BuildPrompt(snapshot))
		require.NoError(t, err)
		assert.Equal(t, snapshot.ID(), parsed.ID())
		f = fixture()
		snapshot, err = CaptureAttachments(t.Context(), f, "issue", "s", "")
		require.NoError(t, err)
		assert.Equal(t, "spec", snapshot.Stage)
	})
	t.Run("reference changes", func(t *testing.T) {
		f := fixture()
		f.mutate = true
		_, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
		require.ErrorContains(t, err, "changed")
	})
	t.Run("escaping plan reference", func(t *testing.T) {
		f := fixture()
		f.content["p"] = []byte("Spec: docs/spec.md")
		_, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
		require.ErrorContains(t, err, "without escaping")
	})
	t.Run("different issue", func(t *testing.T) {
		f := fixture()
		a := f.refs["p"]
		a.IssueUID = "other"
		f.refs["p"] = a
		_, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
		require.ErrorContains(t, err, "same issue")
	})
}

func TestCheckoutSnapshotIDRemainsStable(t *testing.T) {
	snapshot := Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []Artifact{{Kind: "spec", Path: "spec.md", Content: "spec"}}}
	assert.Equal(t, "2e5bf25656e1a665f73dcfae2502a7ee6af83380b2e363f8a7afb23d98e21949", snapshot.ID())
}
