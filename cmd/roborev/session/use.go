package session

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
)

// CLIUseCommands lists commands a person types whose work goes through the daemon; agent, hook, service and own-surface commands stay out.
var CLIUseCommands = map[string]bool{
	"roborev review":                 true,
	"roborev wait":                   true,
	"roborev status":                 true,
	"roborev doctor":                 true,
	"roborev show":                   true,
	"roborev list":                   true,
	"roborev search":                 true,
	"roborev comment":                true,
	"roborev respond":                true,
	"roborev close":                  true,
	"roborev cancel":                 true,
	"roborev fix":                    true,
	"roborev refine":                 true,
	"roborev run":                    true,
	"roborev prompt":                 true,
	"roborev analyze":                true,
	"roborev compact":                true,
	"roborev insights":               true,
	"roborev summary":                true,
	"roborev cost":                   true,
	"roborev stream":                 true,
	"roborev snooze":                 true,
	"roborev pause":                  true,
	"roborev unpause":                true,
	"roborev export reviews":         true,
	"roborev export ci-metrics":      true,
	"roborev export ci-costs":        true,
	"roborev sync now":               true,
	"roborev init":                   true,
	"roborev log":                    true,
	"roborev log clean":              true,
	"roborev repo list":              true,
	"roborev repo show":              true,
	"roborev repo rename":            true,
	"roborev repo move":              true,
	"roborev repo delete":            true,
	"roborev repo merge":             true,
	"roborev legacy-reviews convert": true,
	"roborev legacy-reviews export":  true,
	"roborev legacy-reviews import":  true,
	"roborev backfill-verdicts":      true,
	"roborev backfill-tokens":        true,
	"roborev sync status":            true,
}

// cliUseLifecyclePaths are daemon requests a command can make around its own work; a restart's shutdown must not use up the report.
var cliUseLifecyclePaths = map[string]bool{
	"/api/ping":                      true,
	"/api/shutdown":                  true,
	"/api/shutdown/interrupt":        true,
	"/api/update/prepare":            true,
	"/api/update/renew":              true,
	"/api/update/release":            true,
	daemonapi.TelemetryEventsPath:    true,
	daemonapi.TelemetryAgentCallPath: true,
}

var AgentUseCommands = map[string]bool{
	"roborev agent-hook run":      true,
	"roborev agent-hook fix-done": true,
	"roborev post-commit":         true,
	"roborev enqueue":             true,
	"roborev remap":               true,
}

var (
	CLIGate             telemetry.ClientGate
	CLITelemetryEnabled = telemetry.EnabledFromEnv
	CLIOutputIsTerminal = streamfmt.WriterIsTerminal
	// Each notification retains its own request deadline.
	CLIUseTimeout  = telemetry.NotificationTimeout
	CLIUsePost     = CLIGate.PostAppOpened
	CLIAgentPost   = CLIGate.PostAgentCall
	CLIUseOnce     sync.Once
	CLIUseAgent    bool
	CLIUseEndpoint atomic.Pointer[daemonapi.DaemonEndpoint]
	CLISends       telemetry.SendGroup
)

func SnapshotCLIConsent() {
	enabled := telemetry.EnabledFromEnv()
	CLITelemetryEnabled = func() bool { return enabled }
}

// ArmUse selects human or agent activity for commands that work through the daemon.
func ArmUse(cmd *cobra.Command) {
	path := cli.StableCommandPath(cmd)
	if (!CLIUseCommands[path] && !AgentUseCommands[path]) || !CLITelemetryEnabled() {
		return
	}
	CLIUseAgent = AgentUseCommands[path] || FromSkill
	daemonapi.SetClientResponseObserver(ObserveCLIUse)
}

// CLIUseEligible reports whether resp answers a product request: 2xx and not a lifecycle path.
func CLIUseEligible(req *http.Request, resp *http.Response) bool {
	return resp.StatusCode >= 200 && resp.StatusCode < 300 && !cliUseLifecyclePaths[req.URL.Path]
}

// ObserveCLIUse starts one activity post after the first eligible response from ep.
func ObserveCLIUse(ep daemonapi.DaemonEndpoint, req *http.Request, resp *http.Response) {
	if !CLIUseEligible(req, resp) {
		return
	}
	CLIUseEndpoint.Store(&ep)
	CLIUseOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), CLIUseTimeout)
		CLISends.Go(func() {
			defer cancel()
			if CLIUseAgent {
				CLIAgentPost(ctx, ep.HTTPClient(0), ep.BaseURL()+daemonapi.TelemetryAgentCallPath)
			} else {
				CLIUsePost(ctx, ep.HTTPClient(0), ep.BaseURL()+daemonapi.TelemetryEventsPath, telemetry.SurfaceCLI)
			}
		})
	})
}

func ReportMCPActivity(ctx context.Context, ep daemonapi.DaemonEndpoint) {
	if !CLITelemetryEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, CLIUseTimeout)
	CLISends.Go(func() {
		defer cancel()
		CLIAgentPost(ctx, ep.HTTPClient(0), ep.BaseURL()+daemonapi.TelemetryAgentCallPath)
	})
}

// WaitCLIUse bounds the exit wait for all notifications still in flight.
func WaitCLIUse() {
	CLISends.Wait(telemetry.ExitWaitLimit)
}

// ReportActionOutput bounds best-effort reporting independently of the command's lifetime.
func ReportActionOutput(out io.Writer, event string) {
	if FromSkill || CLIUseAgent || !CLITelemetryEnabled() || !CLIOutputIsTerminal(out) {
		return
	}
	ep := CLIUseEndpoint.Load()
	if ep == nil && (lifecycle.ParsedServerEndpoint == nil || !lifecycle.ParsedServerEndpoint.IsRemote()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), CLIUseTimeout)
	CLISends.Go(func() {
		defer cancel()
		if ep == nil {
			info, err := lifecycle.GetAnyRunningDaemonForStart(ctx)
			if err != nil || info == nil {
				return
			}
			ep = &daemonapi.DaemonEndpoint{Network: info.Network, Address: info.Address}
		}
		_, _ = CLIGate.PostReviewEvent(ctx, ep.HTTPClient(0), ep.BaseURL()+daemonapi.TelemetryEventsPath, event, telemetry.SurfaceCLI)
	})
}
