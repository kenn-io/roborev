package qualityeval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type run struct {
	Status  string
	Verdict *string
}

func parseShow(data []byte) (run, error) {
	var doc struct {
		Job struct {
			Status  string  `json:"status"`
			Verdict *string `json:"verdict"`
		} `json:"job"`
	}
	err := json.NewDecoder(bytes.NewReader(data)).Decode(&doc)
	return run{Status: doc.Job.Status, Verdict: doc.Job.Verdict}, err
}

type tally struct{ Runs, Failed, Flagged int }

func score(runs []run) tally {
	result := tally{Runs: len(runs)}
	for _, r := range runs {
		if r.Status != "done" || r.Verdict == nil || (*r.Verdict != "P" && *r.Verdict != "F") {
			result.Failed++
			continue
		}
		if *r.Verdict == "F" {
			result.Flagged++
		}
	}
	return result
}

func report(arm string, mechanisms []string, cases map[string][]run) string {
	var lines []string
	var vulnerable, controls, failures tally
	for _, mechanism := range mechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe"} {
			name := mechanism + "/" + variant
			s := score(cases[name])
			lines = append(lines, fmt.Sprintf("%s %s: runs %d, flagged %d, failed %d", arm, name, s.Runs, s.Flagged, s.Failed))
			target := &controls
			if variant == "vulnerable" {
				target = &vulnerable
			}
			target.Runs += s.Runs
			target.Failed += s.Failed
			target.Flagged += s.Flagged
			failures.Failed += s.Failed
		}
	}
	valid := vulnerable.Runs - vulnerable.Failed
	lines = append(lines, fmt.Sprintf("%s: catches %d/%d vulnerable, missed %d; false positives %d/%d fixed+safe; failed %d", arm, vulnerable.Flagged, valid, valid-vulnerable.Flagged, controls.Flagged, controls.Runs-controls.Failed, failures.Failed))
	return strings.Join(lines, "\n")
}

func TestQualityScore(t *testing.T) {
	f, err := parseShow([]byte(`{"job":{"status":"done","verdict":"F"},"output":"finding"} trailing`))
	require.NoError(t, err)
	p, err := parseShow([]byte(`{"job":{"status":"done","verdict":"P"}}`))
	require.NoError(t, err)
	missing, err := parseShow([]byte(`{"job":{"status":"done"}}`))
	require.NoError(t, err)
	assert.Equal(t, tally{Runs: 4, Failed: 2, Flagged: 1}, score([]run{f, p, missing, {Status: "failed"}}))
	got := report("baseline", []string{"invoice", "cursor"}, map[string][]run{"invoice/vulnerable": {p, missing}, "invoice/fixed": {f}})
	assert.Contains(t, got, "catches 0/1 vulnerable, missed 1; false positives 1/1 fixed+safe; failed 1")
}
