package daemon

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.kenn.io/roborev/pkg/structuredreview"
)

type ciLabelConfig struct {
	Model     string `json:"model,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}

var ciLabelSchema = jsontext.Value(`{"type":"object","additionalProperties":false,"required":["labels"],"properties":{"labels":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["comment","label","why"],"properties":{"comment":{"type":"integer"},"label":{"type":"string","enum":["real","nit","unlikely","wrong"]},"why":{"type":"string"}}}}}}`)

const ciLabelPrompt = `You are deciding which code review comments deserve a maintainer's attention before a pull request merges. You did not write them. The pull request's code is checked out in the current directory (HEAD against %s). Change nothing.

Be skeptical of each comment, and equally of dismissing it. Read the code it names, its callers, and how the project is really used, then give it exactly one label:
- real: normal use reaches the problem, or the change breaks something it promises, and it's worth fixing before merging. A missing test counts only when risky new behavior has no test at all.
- nit: true, but it can safely wait: wording, naming, structure, extra test coverage, or hardening.
- unlikely: true, but only a timing window or input that normal use doesn't produce reaches it. Name the steps a real user or deployment would take to reach it; if you can't, it's unlikely.
- wrong: the code disproves it, or the change didn't cause it.
How severe the comment sounds and how well it argues count for nothing.

Return a JSON object with labels: {"labels":[{"comment":1,"label":"real|nit|unlikely|wrong","why":"one sentence with the deciding code"}]}

Comments:
`

func labelCIFindings(doc structuredreview.Document, base string, out io.Writer, ask ciAsk) (structuredreview.Document, error) {
	var prompt strings.Builder
	fmt.Fprintf(&prompt, ciLabelPrompt, base)
	for i, f := range doc.Findings {
		fmt.Fprintf(&prompt, "%d. %s: %s Suggested fix: %s\n", i+1, cmp.Or(f.Location, f.File), f.Problem, f.Fix)
	}
	raw, err := ask(prompt.String(), ciLabelSchema)
	if err != nil {
		return doc, err
	}
	var response struct {
		Labels []struct {
			Comment int    `json:"comment"`
			Label   string `json:"label"`
			Why     string `json:"why"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return doc, fmt.Errorf("decode labels: %w", err)
	}
	labels := make(map[int][]structuredreview.CheckLabel)
	for _, l := range response.Labels {
		encoded, _ := json.Marshal(l)
		fmt.Fprintf(out, "CI label: %s\n", encoded)
		labels[l.Comment] = append(labels[l.Comment], structuredreview.CheckLabel{Label: l.Label, Reason: l.Why})
	}
	// Keep the original review intact if the scope reports a breach.
	doc.Findings = slices.Clone(doc.Findings)
	check := *doc.Check
	check.Findings = slices.Clone(check.Findings)
	doc.Check = &check
	kept := 0
	for i := range check.Findings {
		entry := &check.Findings[i]
		if entry.Outcome != structuredreview.CheckKept {
			continue
		}
		f := &doc.Findings[kept]
		kept++
		entry.Labels = labels[kept]
		if len(entry.Labels) != 1 || strings.TrimSpace(entry.Labels[0].Reason) == "" {
			continue
		}
		switch entry.Labels[0].Label {
		case "real":
			f.Nit, f.Unlikely = false, false
		case "nit":
			f.Nit, f.Unlikely = true, false
		case "unlikely", "wrong":
			f.Nit, f.Unlikely = false, true
		}
	}
	return doc, nil
}
