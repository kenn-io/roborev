package rebuttal

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestMatchFindingUnique(t *testing.T) {
	fs := []structuredreview.Finding{{Severity: "high", Problem: "bug text", Fix: "repair"}, {Severity: "low", Problem: "other bug", Fix: "repair"}}
	assert.Equal(t, 0, MatchFinding("bug\n text", fs))
	assert.Equal(t, -1, MatchFinding("repair", fs))
	assert.Equal(t, -1, MatchFinding("", fs))
	assert.Equal(t, -1, MatchFinding("missing", fs))
}

func TestMatchFindingRenderedReview(t *testing.T) {
	doc := structuredreview.Document{
		Summary: "Review results",
		Findings: []structuredreview.Finding{
			{Severity: "high", Location: "worker.go:12", Problem: "Cancellation loses the result", Fix: "Save before returning"},
			{Severity: "medium", Problem: "The retry repeats a completed operation", Fix: "Check completion before retrying"},
			{Severity: "low", Location: "output.go:8", Problem: "The count includes unrelated records", Fix: "Filter by repository"},
		},
	}
	_, findings, ok := strings.Cut(doc.Markdown(""), "## Findings\n")
	require.True(t, ok)
	excerpts := strings.Split(strings.TrimSpace(findings), "\n### ")
	require.Len(t, excerpts, len(doc.Findings))
	for i, excerpt := range excerpts {
		if i > 0 {
			excerpt = "### " + excerpt
		}
		assert.Equal(t, i, MatchFinding(excerpt, doc.Findings))
	}
	assert.Equal(t, -1, MatchFinding(findings, doc.Findings))
}

func FuzzSelection(f *testing.F) {
	f.Add("version", "finding", "body")
	f.Add("v", "\n marker \x00", "quoted\ntext")
	f.Fuzz(func(t *testing.T, version, finding, body string) {
		s := Selection{ReviewUUID: version, Finding: finding}
		prompt, err := EncodeSelection(s, body)
		if err != nil {
			return
		}
		got, err := DecodeSelection(prompt)
		require.NoError(t, err)
		assert.Equal(t, s, got)
		_, err = DecodeSelection("quoted: " + prompt)
		require.Error(t, err)
	})
}

func FuzzMatchFinding(f *testing.F) {
	f.Add("a bug", "repair")
	f.Fuzz(func(t *testing.T, problem, fix string) {
		fs := []structuredreview.Finding{{Severity: "high", Problem: problem, Fix: fix}}
		idx := MatchFinding(problem, fs)
		if strings.TrimSpace(problem) == "" {
			assert.Equal(t, -1, idx)
		} else {
			assert.Equal(t, 0, idx)
		}
		assert.Equal(t, -1, MatchFinding(problem, append(fs, fs...)))
	})
}

func TestSelectionRejectsMalformedBindings(t *testing.T) {
	unknownMember := selectionPrefix + base64.RawStdEncoding.EncodeToString([]byte(`{"review_uuid":"v1","finding":"bug","extra":1}`)) + "\nbody"
	truncated := selectionPrefix + base64.RawStdEncoding.EncodeToString([]byte(`{"review_uuid":"v1","finding":"bug"`)) + "\nbody"
	for _, tc := range []struct {
		name    string
		prompt  string
		unbound bool
	}{
		{name: "old unbound", prompt: "old unbound prompt", unbound: true},
		{name: "missing newline", prompt: selectionPrefix + "e30", unbound: false},
		{name: "bad base64", prompt: selectionPrefix + "!\nbody", unbound: false},
		{name: "empty object", prompt: selectionPrefix + "e30\nbody", unbound: false},
		{name: "unknown key only", prompt: selectionPrefix + "eyJvdGhlciI6MX0\nbody", unbound: false},
		{name: "unknown member after review_uuid", prompt: unknownMember, unbound: false},
		{name: "truncated json after fields", prompt: truncated, unbound: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeSelection(tc.prompt)
			require.Error(t, err)
			assert.Zero(t, got, "error must not leak partially decoded selection")
			assert.Equal(t, tc.unbound, errors.Is(err, ErrUnbound))
		})
	}
	_, err := EncodeSelection(Selection{ReviewUUID: "version", Finding: " \n"}, "body")
	require.Error(t, err)
}
