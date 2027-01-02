package setup

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
)

func checkDoctorDaemon(env *doctorEnv) []doctorCheck {
	if !env.daemonUp() {
		c := doctorCheck{
			ID: "daemon.running", Category: "daemon", Status: doctorWarn,
			Summary: "no responsive daemon found",
			Details: []string{env.pingErr.Error(), "checks that need the daemon were skipped"},
		}
		if errors.Is(env.pingErr, daemonapi.ErrClientConfig) {
			c.Summary = "cannot reach the daemon: invalid client configuration"
			c.Fix = lifecycle.ClientConfigHint()
		} else if daemonapi.IsDaemonAccessError(env.pingErr) {
			c.Summary = "cannot reach the daemon: access denied"
			if errors.Is(env.pingErr, daemonapi.ErrDaemonAccessDenied) {
				c.Summary = "the daemon refused the key because it is missing or wrong"
				c.Fix = daemonapi.LocalAuthKeyHint
			} else {
				c.Fix = "check [daemon_tls] in the global config; if roborev runs in a sandbox, allow loopback or Unix socket access and retry"
			}
		} else if len(env.liveRuntimes) > 0 {
			summary, fix := hungDaemonAdvice(env.liveRuntimes)
			c.Summary = summary
			c.Fix = fix
		} else {
			if log := lifecycle.StoppedDaemonLog(); log != "" {
				c.Details = append(c.Details, "startup log: "+log)
			}
			command, advice := lifecycle.DaemonStartAdvice()
			c.Fix = command
			if command == "" {
				c.Fix = advice
			}
		}
		return []doctorCheck{c}
	}

	out := []doctorCheck{{
		ID: "daemon.running", Category: "daemon", Status: doctorOK,
		Summary: fmt.Sprintf("daemon is running (pid %d)", env.ping.PID),
	}}
	if env.initialPingErr != nil {
		out[0].Status = doctorWarn
		out[0].Summary = fmt.Sprintf("daemon was unreachable before agent checks and is now running (pid %d)", env.ping.PID)
		out[0].Details = []string{env.initialPingErr.Error(), "MCP readiness checks may have started the daemon"}
	}
	if env.ping.Version != version.Version {
		out = append(out, doctorCheck{
			ID: "daemon.version", Category: "daemon", Status: doctorWarn,
			Summary: fmt.Sprintf("daemon runs %s but this CLI is %s", env.ping.Version, version.Version),
			Fix:     "roborev daemon restart",
		})
	}

	if status, err := env.daemon.Status(env.ctx); err != nil {
		out = append(out, doctorCheck{
			ID: "daemon.status", Category: "daemon", Status: doctorWarn,
			Summary: "daemon status is unavailable", Details: []string{err.Error()},
		})
	} else if status.QueuePaused {
		out = append(out, doctorCheck{
			ID: "daemon.queue_paused", Category: "daemon", Status: doctorWarn,
			Summary: fmt.Sprintf("review queue is paused; %d job(s) waiting", status.QueuedJobs),
			Fix:     "roborev unpause",
		})
	}

	health, err := env.daemon.Health(env.ctx)
	if err != nil {
		out = append(out, doctorCheck{
			ID: "daemon.health", Category: "daemon", Status: doctorWarn,
			Summary: "daemon health is unavailable", Details: []string{err.Error()},
		})
		return out
	}
	var unhealthy []string
	for _, comp := range health.Components {
		if !comp.Healthy {
			unhealthy = append(unhealthy, fmt.Sprintf("%s: %s", comp.Name, deref(comp.Message)))
		}
	}
	if len(unhealthy) > 0 {
		out = append(out, doctorCheck{
			ID: "daemon.health", Category: "daemon", Status: doctorWarn,
			Summary: "daemon reports unhealthy components", Details: unhealthy,
			Fix: "run 'roborev status' for detail; 'roborev daemon restart' clears stuck workers",
		})
	}
	if health.ErrorCount24H > 0 {
		c := doctorCheck{
			ID: "daemon.errors", Category: "daemon", Status: doctorInfo,
			Summary: fmt.Sprintf("daemon warnings and errors in the last 24 hours: %d", health.ErrorCount24H),
			Fix:     "run 'roborev log' or read errors.log in the roborev data directory",
		}
		for i, e := range health.RecentErrors {
			if i == 3 {
				break
			}
			c.Details = append(c.Details, fmt.Sprintf("%s: %s", e.Component, doctorFirstLine(e.Message)))
		}
		out = append(out, c)
	}
	return out
}

func hungDaemonAdvice(runtimes []*daemonapi.RuntimeInfo) (summary, fix string) {
	var pids []int
	for _, info := range runtimes {
		if info != nil && info.PID > 0 && !slices.Contains(pids, info.PID) {
			pids = append(pids, info.PID)
		}
	}
	slices.Sort(pids)
	_, startAdvice := lifecycle.DaemonStartAdvice()
	thenStart := ""
	if startAdvice != "" {
		thenStart = ", then " + startAdvice
	}
	if len(pids) == 1 {
		pid := pids[0]
		summary = fmt.Sprintf("daemon (pid %d) is running but not answering", pid)
		if runtime.GOOS == "windows" {
			fix = fmt.Sprintf("stop pid %d (for example 'taskkill /PID %d /F')%s", pid, pid, thenStart)
		} else {
			fix = fmt.Sprintf("stop pid %d (for example 'kill %d', or 'kill -9 %d' if it does not exit)%s", pid, pid, pid, thenStart)
		}
		return summary, fix
	}
	if len(pids) > 1 {
		pidStrings := make([]string, len(pids))
		for i, pid := range pids {
			pidStrings[i] = strconv.Itoa(pid)
		}
		list := strings.Join(pidStrings, ", ")
		summary = fmt.Sprintf("daemon processes (pids %s) are running but not answering", list)
		fix = fmt.Sprintf("stop those processes (pids %s)%s", list, thenStart)
		return summary, fix
	}
	return "daemon is running but not answering", "stop the hung daemon process" + thenStart
}
