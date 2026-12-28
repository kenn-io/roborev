package report

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/storage/jobcost"
)

func TestFormatCostLine(t *testing.T) {
	assert := assert.New(t)

	assert.Equal(
		"Approx cost: ~$1.75  (3/4 jobs fully priced)",
		formatCostLine(jobcost.CostAggregate{TotalUSD: 1.75, JobsWithCost: 3, JobsTotal: 4}),
	)
	assert.Equal(
		"Approx cost: ~$0.25",
		formatCostLine(jobcost.CostAggregate{TotalUSD: 0.25, JobsWithCost: 1, JobsTotal: 1, Complete: true}),
	)
	assert.Equal(
		"No eligible agent-spend jobs in scope yet.",
		formatCostLine(jobcost.CostAggregate{}),
	)
}

func TestCostStdout(t *testing.T) {
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/cost", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.MarshalWrite(w, jobcost.CostAggregate{JobsTotal: 1, JobsWithCost: 1, Complete: true, TotalUSD: 1.75}))
	}).Build()

	assert.Equal(t, "Approx cost: ~$1.75\n", clitest.RunForStdout(t, CostCmd(), "--all"))
}
