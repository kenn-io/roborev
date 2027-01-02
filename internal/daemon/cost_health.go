package daemon

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/tokens"
)

// costSourceHealth checks availability only: it never executes agentsview,
// reads credentials or session data, or contacts a configured HTTP provider.
func costSourceHealth(cfg *config.Config) storage.ComponentHealth {
	health := storage.ComponentHealth{Name: "cost", Healthy: true}
	if tokens.UsageSourceAvailable(cfg) {
		return health
	}
	health.Healthy = false
	health.Message = "no usage source: agentsview is not on the daemon PATH; install agentsview or configure agentsview.url or cost.endpoint to record token usage and cost"
	return health
}

const (
	// costPriceDelay is how long a usage source may take to index a session.
	costPriceDelay      = time.Hour
	costPriceSampleAge  = 24 * time.Hour
	costPriceSample     = 100
	costPriceMinReviews = 5
	// costPriceHistory matches how long the daemon keeps looking for a late price.
	costPriceHistory = 7 * 24 * time.Hour
)

// costHealth also reports a source that is available but no longer prices
// reviews. It reads only roborev's own records.
func costHealth(ctx context.Context, cfg *config.Config, db *storage.DB) storage.ComponentHealth {
	health := costSourceHealth(cfg)
	if !health.Healthy {
		return health
	}
	now := time.Now()
	recent, err := jobcost.GetRecentPricing(ctx, db, costPriceSample,
		now.Add(-costPriceSampleAge), now.Add(-costPriceDelay), now.Add(-costPriceHistory))
	if err != nil {
		health.Healthy, health.Message = false, err.Error()
		return health
	}
	if recent.Reviews >= costPriceMinReviews && recent.Unpriced*2 > recent.Reviews {
		health.Healthy = false
		health.Message = fmt.Sprintf("%d of the last %d reviews that ended over an hour ago have no price; check that the usage source still indexes new sessions",
			recent.Unpriced, recent.Reviews)
	}
	return health
}
