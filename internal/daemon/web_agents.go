package daemon

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) humaRecheckAgents(ctx context.Context, _ *struct{}) (*RecheckAgentsOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	result, started := s.agentHealth.startRecheck(s.configWatcher.Config)
	if !started {
		if s.agentHealth.ctx.Err() != nil {
			return nil, huma.Error503ServiceUnavailable("daemon is shutting down")
		}
		return nil, huma.Error504GatewayTimeout("an agent check is already running")
	}
	budget := s.recheckBudget
	if budget <= 0 {
		budget = 5 * time.Second
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case checked := <-result:
		if s.agentHealth.ctx.Err() != nil {
			return nil, huma.Error503ServiceUnavailable("daemon is shutting down")
		}
		if checked.probeErr != nil && !checked.availability.manual {
			return nil, huma.Error502BadGateway("could not check login shell PATH", checked.probeErr)
		}
		out := &RecheckAgentsOutput{}
		out.Body.ReviewAgentsAvailable = checked.availability.manual
		out.Body.AutomaticReviewAgentsAvailable = checked.availability.automatic
		return out, nil
	case <-s.agentHealth.ctx.Done():
		return nil, huma.Error503ServiceUnavailable("daemon is shutting down")
	case <-ctx.Done():
		return nil, huma.Error504GatewayTimeout("agent check timed out")
	case <-timer.C:
		return nil, huma.Error504GatewayTimeout("agent check timed out")
	}
}
