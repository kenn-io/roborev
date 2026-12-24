package workerpool

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestLabelCIFindings(t *testing.T) {
	doc, err := ApplyCICheck(structuredreview.Document{Findings: []structuredreview.Finding{
		{Severity: "medium", Problem: "refuted"},
		{Severity: "medium", Problem: "lost data", Nit: true, Unlikely: true},
		{Severity: "medium", Problem: "wording"},
	}}, jsontext.Value(`{"verdicts":[{"finding":1,"keep":false,"reason":"wrong","evidence":"code"}]}`), io.Discard)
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
		{"unknown label", `{"comment":1,"label":"maybe","why":"code evidence"}`, true, true, 1},
		{"duplicate", `{"comment":1,"label":"real","why":"code evidence"},{"comment":1,"label":"nit","why":"code evidence"}`, true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := labelCIFindings(doc, "base", io.Discard, func(prompt string, _ jsontext.Value) (jsontext.Value, error) {
				assert.Contains(t, prompt, "HEAD against base")
				assert.NotContains(t, prompt, "refuted")
				labels := `{"comment":2,"label":"nit","why":"style"}`
				if tc.labels != "" {
					labels += "," + tc.labels
				}
				return jsontext.Value(`{"labels":[` + labels + `]}`), nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.nit, got.Findings[0].Nit)
			assert.Equal(t, tc.unlikely, got.Findings[0].Unlikely)
			assert.True(t, got.Findings[1].Nit)
			assert.Empty(t, got.Check.Findings[0].Labels)
			assert.Len(t, got.Check.Findings[1].Labels, tc.count)
			assert.Equal(t, []structuredreview.CheckLabel{{Label: "nit", Reason: "style"}}, got.Check.Findings[2].Labels)
			assert.False(t, got.Check.Findings[2].Finding.Nit)
			assert.False(t, doc.Findings[1].Nit)
			assert.Empty(t, doc.Check.Findings[2].Labels)
		})
	}
	got, err := labelCIFindings(doc, "base", io.Discard, func(string, jsontext.Value) (jsontext.Value, error) { return nil, errors.New("agent failed") })
	require.Error(t, err)
	assert.Equal(t, doc, got)
}
