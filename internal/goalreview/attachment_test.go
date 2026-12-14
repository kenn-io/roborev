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

func (f *attachmentFixture) ResolveAttachments(_ context.Context, _ string, ids []string) ([]kata.Attachment, error) {
	f.calls++
	result := make([]kata.Attachment, 0, len(ids))
	for _, id := range ids {
		a := f.refs[id]
		if f.mutate && f.calls > 1 {
			a.Version = "changed"
		}
		result = append(result, a)
	}
	return result, nil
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
}

func TestCheckoutSnapshotIDRemainsStable(t *testing.T) {
	snapshot := Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []Artifact{{Kind: "spec", Path: "spec.md", Content: "spec"}}}
	assert.Equal(t, "2e5bf25656e1a665f73dcfae2502a7ee6af83380b2e363f8a7afb23d98e21949", snapshot.ID())
}

func TestAttachmentPlanSpecReference(t *testing.T) {
	for _, tc := range []struct {
		ref   string
		valid bool
	}{
		{"feature-design.md", true},
		{"docs/superpowers/specs/feature-design.md", true},
		{"docs/feature-design.md", false},
		{"other/docs/superpowers/specs/feature-design.md", false},
		{"../docs/superpowers/specs/feature-design.md", false},
		{"/docs/superpowers/specs/feature-design.md", false},
		{"docs/superpowers/specs/sub/feature-design.md", false},
		{"docs/superpowers/specs/other-design.md", false},
		{"./docs/superpowers/specs/feature-design.md", false},
		{`docs\superpowers\specs\feature-design.md`, false},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			f := &attachmentFixture{refs: map[string]kata.Attachment{"s": {ID: "s", Name: "feature-design.md", Version: "v1", IssueUID: "uid", Project: "example"}, "p": {ID: "p", Name: "plan.md", Version: "v2", IssueUID: "uid", Project: "example"}}, content: map[string][]byte{"s": []byte("spec"), "p": []byte("Spec: " + tc.ref)}}
			_, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
			if tc.valid {
				require.NoError(t, err)
				assert.Equal(t, 2, f.calls)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestAttachmentFindingProvenance(t *testing.T) {
	snapshot := Snapshot{Source: "superpowers", Stage: "plan", Artifacts: []Artifact{{Kind: "spec", Path: "feature-design.md@v1", Content: "spec", Attachment: kata.Attachment{ID: "s"}}, {Kind: "plan", Path: "plan.md@v2", Content: "plan", Attachment: kata.Attachment{ID: "p"}}}, Issues: []kata.Issue{{ShortID: "abcd", Status: "open"}}}
	findings := []Finding{{Severity: "medium", Message: "graph mismatch", Fix: "fix", Location: Location{KataID: "abcd"}}, {Severity: "low", Message: "unanchored", Fix: "fix"}}
	doc := DocumentWithSnapshot(findings, snapshot)
	assert.Contains(t, doc.Summary, "feature-design.md@v1")
	assert.Contains(t, doc.Summary, "plan.md@v2")
	assert.Equal(t, "Kata abcd", doc.Findings[0].Location)
	assert.Empty(t, doc.Findings[1].Location)
	assert.Equal(t, findings, FindingsFromDocument(doc, snapshot))
	assert.Contains(t, doc.Markdown(""), "feature-design.md@v1")
	assert.Contains(t, RenderWithSnapshot(findings, snapshot), "plan.md@v2")
	assert.Contains(t, RenderWithSnapshot(nil, snapshot), "feature-design.md@v1")
	assert.Equal(t, "Goal review complete.", Document(findings).Summary)
}

func TestAttachmentSameNameAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		planVersion string
		planContent string
		valid       bool
	}{
		{"distinct versions without reference", "v2", "plan", true},
		{"distinct versions with reference", "v2", "Spec: spec.md\nplan", false},
		{"same version without reference", "v1", "plan", false},
		{"same version with reference", "v1", "Spec: spec.md\nplan", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &attachmentFixture{refs: map[string]kata.Attachment{"s": {ID: "s", Name: "spec.md", Version: "v1", Project: "example"}, "p": {ID: "p", Name: "spec.md", Version: tc.planVersion, Project: "example"}}, content: map[string][]byte{"s": []byte("spec"), "p": []byte(tc.planContent)}}
			snapshot, err := CaptureAttachments(t.Context(), f, "issue", "s", "p")
			if tc.valid {
				require.NoError(t, err)
				require.Len(t, snapshot.Artifacts, 2)
				assert.NotEqual(t, snapshot.Artifacts[0].Path, snapshot.Artifacts[1].Path)
			} else {
				require.ErrorContains(t, err, "ambiguous")
			}
		})
	}
}
