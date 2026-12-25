package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

func TestFormatCostLine(t *testing.T) {
	assert := assert.New(t)

	assert.Equal(
		"Approx cost: ~$1.75  (3/4 jobs fully priced)",
		formatCostLine(storage.CostAggregate{TotalUSD: 1.75, JobsWithCost: 3, JobsTotal: 4}),
	)
	assert.Equal(
		"Approx cost: ~$0.25",
		formatCostLine(storage.CostAggregate{TotalUSD: 0.25, JobsWithCost: 1, JobsTotal: 1, Complete: true}),
	)
	assert.Equal(
		"Approx cost: >$0.00  (1/2 jobs fully priced)",
		formatCostLine(storage.CostAggregate{TotalUSD: 0.003, JobsWithCost: 1, JobsTotal: 2}),
	)
	assert.Equal(
		">$0.00 (1/2 priced)",
		formatFindingSpend(storage.CostAggregate{JobsWithCost: 1, JobsTotal: 2}, 0.003),
	)
	assert.Equal(
		"No eligible agent-spend jobs in scope yet.",
		formatCostLine(storage.CostAggregate{}),
	)
}
