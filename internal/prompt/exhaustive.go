package prompt

import (
	"fmt"
	"math"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/review/autotype"
)

// exhaustiveFindingsPer100Lines sets how many findings an exhaustive review is
// told to expect per 100 changed lines. On ReviewBench's 25-PR test set, six
// and twelve per 100 found about the same share of known issues (33.0% and
// 33.2%), and six kept precision higher (98.1% and 96.9%).
const exhaustiveFindingsPer100Lines = 6

// maxExpectedFindings caps the finding count an exhaustive review is told to
// expect. The most findings any single review made on ReviewBench's 25-PR
// test set was 40, on a 13,575-line change; a straight rate there would ask
// for hundreds.
const maxExpectedFindings = 40

// exhaustiveInstruction returns the section that turns a default review into
// an exhaustive one, or "" for any other review type. It goes after the diff
// and sizes its expectation by the diff the reviewer sees.
func exhaustiveInstruction(reviewType, diff string) string {
	if reviewType != config.ReviewTypeExhaustive {
		return ""
	}
	lines := autotype.CountChangedLines(diff)
	return fmt.Sprintf(`

## Exhaustive review

Be exhaustive: report every problem you can support, not only the most serious
few. Low-severity findings are wanted when they are concrete and a maintainer
would act on them. This change has %d changed lines. A thorough review
of a change this size usually has %d or more findings spread across
several kinds of problem; a clean change may have fewer.
`, lines, expectedFindings(lines))
}

// expectedFindings is exhaustiveFindingsPer100Lines findings per 100 changed
// lines, rounded, at least 1 and at most maxExpectedFindings.
func expectedFindings(changedLines int) int {
	n := int(math.Round(float64(changedLines) * exhaustiveFindingsPer100Lines / 100))
	return min(max(n, 1), maxExpectedFindings)
}
