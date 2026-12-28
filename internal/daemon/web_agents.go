package daemon

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/daemonapi"
)

func (s *Server) humaRecheckAgents(ctx context.Context, _ *struct{}) (*daemonapi.RecheckAgentsOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	result, started := s.agentHealth.startRecheck(s.configWatcher.Config)
	if !started {
		return nil, huma.Error503ServiceUnavailable("daemon is shutting down")
	}
	timer := time.NewTimer(s.recheckBudget)
	defer timer.Stop()
	select {
	case checked := <-result:
		if checked.probeErr != nil && (!checked.availability.manual || !checked.availability.automatic) {
			return nil, huma.Error502BadGateway("could not check login shell PATH", checked.probeErr)
		}
		out := &daemonapi.RecheckAgentsOutput{}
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
