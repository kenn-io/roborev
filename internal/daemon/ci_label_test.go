package daemon

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestCILabelComment(t *testing.T) {
	doc, err := applyCICheck(structuredreview.Document{Findings: []structuredreview.Finding{
		{Problem: "refuted"}, {Severity: "medium", Problem: "wording"}, {Severity: "medium", Problem: "lost data", Nit: true},
		{Severity: "high", Problem: "high risk"}, {Severity: "medium", Topic: structuredreview.TopicSecurity, Problem: "security risk"},
	}}, jsontext.Value(`{"verdicts":[{"finding":1,"keep":false,"reason":"wrong","evidence":"code"}]}`), io.Discard)
	require.NoError(t, err)
	got, err := labelCIFindings(doc, "base", io.Discard, func(prompt string, _ jsontext.Value) (jsontext.Value, error) {
		assert.Contains(t, prompt, "HEAD against base")
		assert.NotContains(t, prompt, "refuted")
		return jsontext.Value(`{"labels":[{"comment":2,"label":"real","why":"common"},{"comment":1,"label":"nit","why":"style"},{"comment":3,"label":"wrong","why":"code evidence"},{"comment":4,"label":"wrong","why":"code evidence"}]}`), nil
	})
	require.NoError(t, err)
	assert.Empty(t, got.Check.Findings[0].Labels)
	assert.Equal(t, []structuredreview.CheckLabel{{Label: "nit", Reason: "style"}}, got.Check.Findings[1].Labels)
	assert.True(t, got.Check.Findings[2].Finding.Nit)
	assert.False(t, doc.Findings[0].Nit)
	assert.Empty(t, doc.Check.Findings[1].Labels)
	text, fold := review.FormatCommentWithFold(review.PrepareComment(review.CommentConfig{}, review.ReviewResult{Structured: &got}))
	require.NotNil(t, fold)
	assert.Contains(t, text[:fold.Start], "lost data")
	assert.Contains(t, text[:fold.Start], "high risk")
	assert.Contains(t, text[:fold.Start], "security risk")
	assert.NotContains(t, text[:fold.Start], "wording")
	assert.Contains(t, text[fold.Start:], "wording")
}

func TestCILabelFallback(t *testing.T) {
	doc, err := applyCICheck(structuredreview.Document{Findings: []structuredreview.Finding{{Nit: true, Unlikely: true}}}, jsontext.Value(`{}`), io.Discard)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, labels  string
		nit, unlikely bool
		count         int
	}{
		{"real", `{"comment":1,"label":"real","why":"code evidence"}`, false, false, 1},
		{"nit", `{"comment":1,"label":"nit","why":"code evidence"}`, true, false, 1},
		{"unlikely", `{"comment":1,"label":"unlikely","why":"code evidence"}`, false, true, 1},
		{"wrong", `{"comment":1,"label":"wrong","why":"code evidence"}`, false, true, 1},
		{"blank reason", `{"comment":1,"label":"real","why":"  \t "}`, true, true, 1},
		{"missing", "", true, true, 0},
		{"unknown number", `{"comment":2,"label":"real","why":"code evidence"}`, true, true, 0},
		{"unknown label", `{"comment":1,"label":"maybe","why":"code evidence"}`, true, true, 1},
		{"duplicate", `{"comment":1,"label":"real","why":"code evidence"},{"comment":1,"label":"nit","why":"code evidence"}`, true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := labelCIFindings(doc, "base", io.Discard, func(string, jsontext.Value) (jsontext.Value, error) {
				return jsontext.Value(`{"labels":[` + tc.labels + `]}`), nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.nit, got.Findings[0].Nit)
			assert.Equal(t, tc.unlikely, got.Findings[0].Unlikely)
			assert.Len(t, got.Check.Findings[0].Labels, tc.count)
		})
	}
	got, err := labelCIFindings(doc, "base", io.Discard, func(string, jsontext.Value) (jsontext.Value, error) { return nil, errors.New("agent failed") })
	require.Error(t, err)
	assert.Equal(t, doc, got)
}
