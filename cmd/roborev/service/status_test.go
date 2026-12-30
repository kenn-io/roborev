package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/version"
)

func TestStatusCmdWarnsAboutInactivePostApplypatch(t *testing.T) {
	repo := clitest.InitNoDaemonSetup(t)
	require.NoError(t, githook.InstallAllWithOptions(repo.HooksDir, githook.InstallOptions{}))
	require.NoError(t, os.Chmod(filepath.Join(repo.HooksDir, "post-applypatch"), 0o644))
	md := statusDaemon(t, storage.DaemonStatus{Version: version.Version}, storage.HealthStatus{Healthy: true, Version: version.Version})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
	assert.Contains(t, output, "Warning: post-applypatch hook")
}

func TestStatusCmdMarksRemoteAutoDesign(t *testing.T) {
	local, remote := uuid.New(), uuid.New()
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{Version: version.Version, MachineID: &local})
			return true
		},
		OnGetJobs: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			jobs := []storage.ReviewJob{
				{ID: 1, GitRef: "local", RepoName: "project", Source: storage.JobSourceAutoDesign, SourceMachineID: &local},
				{ID: 2, GitRef: "remote", RepoName: "project", Source: storage.JobSourceAutoDesign, SourceMachineID: &remote},
			}
			clitest.WriteJobs(w, jobs)
			return true
		},
	})
	defer md.Close()
	output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
	assert.Regexp(t, `(?m)^\s*1\s+local\s+project\s*$`, output)
	assert.Regexp(t, `(?m)^\s*2\s+remote\s+project \[remote\]\s*$`, output)
}

type statusJSONOutput struct {
	Running bool                 `json:"running"`
	WebURL  string               `json:"web_url,omitempty"`
	Daemon  storage.DaemonStatus `json:"daemon"`
	Jobs    []storage.ReviewJob  `json:"jobs,omitempty"`
	Error   string               `json:"error,omitempty"`
}

func TestStatusCmdWebUI(t *testing.T) {
	for _, tc := range []struct {
		name               string
		runtime            daemonapi.RuntimeInfo
		jsonMode           bool
		wantLine           string
		wantWebURL         string
		wantDisabledReason string
	}{
		{
			name:     "text shows web UI URL",
			runtime:  daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"},
			wantLine: "Web UI: https://reviews.example.com\n",
		},
		{
			name:     "text shows unavailable web UI",
			runtime:  daemonapi.RuntimeInfo{},
			wantLine: "Web UI: unavailable\n",
		},
		{
			name:     "text explains web disabled reason",
			runtime:  daemonapi.RuntimeInfo{WebDisabledReason: daemonapi.WebDisabledReasonMissingAssets},
			wantLine: "Web UI: disabled (this build has no embedded web assets; reinstall from an official release)\n",
		},
		{
			name:     "json includes empty web_url when unavailable",
			runtime:  daemonapi.RuntimeInfo{},
			jsonMode: true,
		},
		{
			name:               "json includes web_disabled_reason",
			runtime:            daemonapi.RuntimeInfo{WebDisabledReason: daemonapi.WebDisabledReasonConfig},
			jsonMode:           true,
			wantDisabledReason: daemonapi.WebDisabledReasonConfig,
		},
		{
			name:       "json includes web_url",
			runtime:    daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"},
			jsonMode:   true,
			wantWebURL: "https://reviews.example.com",
		},
		{
			name: "json includes prefixed web_url",
			runtime: daemonapi.RuntimeInfo{
				WebOrigin:   "https://reviews.example.com",
				WebBasePath: "/roborev-ci",
			},
			jsonMode:   true,
			wantWebURL: "https://reviews.example.com/roborev-ci/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
			defer md.Close()

			rt := tc.runtime
			withStatusWebRuntime(t, func() (*daemonapi.RuntimeInfo, error) {
				return &rt, nil
			})

			output := clitest.CaptureStdout(t, func() {
				cmd := StatusCmd()
				if tc.jsonMode {
					cmd.SetArgs([]string{"--json"})
				}
				require.NoError(t, cmd.Execute())
			})

			if !tc.jsonMode {
				assert.Contains(t, output, tc.wantLine)
				return
			}

			var raw map[string]any
			require.NoError(t, json.Unmarshal([]byte(output), &raw))
			assert.Contains(t, raw, "web_url")

			var parsed struct {
				WebURL            string `json:"web_url"`
				WebDisabledReason string `json:"web_disabled_reason"`
			}
			require.NoError(t, json.Unmarshal([]byte(output), &parsed))
			assert.Equal(t, tc.wantWebURL, parsed.WebURL)
			assert.Equal(t, tc.wantDisabledReason, parsed.WebDisabledReason)
		})
	}
}

func TestDaemonStatusUsesSharedStatusOutput(t *testing.T) {
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
	defer md.Close()

	withStatusWebRuntime(t, func() (*daemonapi.RuntimeInfo, error) {
		return &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil
	})

	output := clitest.CaptureStdout(t, func() {
		cmd := DaemonCmd()
		cmd.SetArgs([]string{"status"})
		require.NoError(t, cmd.Execute())
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Web UI: https://reviews.example.com\n")
}

func withStatusWebRuntime(t *testing.T, discover func() (*daemonapi.RuntimeInfo, error)) {
	t.Helper()
	original := StatusDiscover
	StatusDiscover = discover
	t.Cleanup(func() { StatusDiscover = original })
}

func TestStatusCmdReturnsRuntimeReadError(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	readErr := &os.PathError{Op: "readdir", Path: "runtime", Err: os.ErrInvalid}
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, readErr }
	cmd := StatusCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var err error
	output := clitest.CaptureStdout(t, func() { err = cmd.Execute() })
	require.ErrorIs(t, err, readErr)
	assert.NotContains(t, output, "Daemon: not running")
}

func TestStatusCmdReportsAccessDeniedAsSandboxRestriction(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, daemonapi.ErrDaemonAccessDenied }
	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: status unavailable")
	assert.Contains(t, output, "Web UI: unavailable")
	assert.Contains(t, output, "sandbox")
	assert.Contains(t, output, "loopback or Unix socket")
	assert.NotContains(t, output, "Daemon: not running")
	assert.NotContains(t, output, "roborev daemon start")
}

func TestStatusCmdJSONReportsAccessDeniedAsRunning(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, daemonapi.ErrDaemonAccessDenied }
	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		cmd.SetArgs([]string{"--json"})
		err := cmd.Execute()
		require.NoError(t, err)
	})

	var parsed statusJSONOutput
	require.NoError(t, json.Unmarshal([]byte(output), &parsed))
	assert.True(t, parsed.Running)
	assert.Contains(t, parsed.Error, "sandbox")
	assert.Contains(t, parsed.Error, "loopback or Unix socket")
}

func TestStatusCmdDoesNotReportNotRunningWhenStatusRequestTimesOut(t *testing.T) {
	oldTimeout := lifecycle.StatusRequestTimeout
	lifecycle.StatusRequestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { lifecycle.StatusRequestTimeout = oldTimeout })
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
			<-r.Context().Done()
			return true
		},
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Status: unavailable")
	assert.NotContains(t, output, "Daemon: not running")
}

func TestStatusCmdReportsHTTPErrorAsUnavailable(t *testing.T) {
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"detail": "snooze status unavailable",
			})
			return true
		},
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Status: unavailable")
	assert.Contains(t, output, "500 Internal Server Error")
	assert.NotContains(t, output, "Jobs:")
}

func TestStatusCmdJSONReportsHTTPErrorAsUnavailable(t *testing.T) {
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"detail": "snooze status unavailable",
			})
			return true
		},
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		cmd.SetArgs([]string{"--json"})
		err := cmd.Execute()
		require.NoError(t, err)
	})

	var parsed statusJSONOutput
	require.NoError(t, json.Unmarshal([]byte(output), &parsed))
	assert.True(t, parsed.Running)
	assert.Contains(t, parsed.Error, "500 Internal Server Error")
	assert.Empty(t, parsed.Jobs)
}

func TestStatusCmdJSONIncludesDaemonEndpoint(t *testing.T) {
	md := statusDaemon(t, storage.DaemonStatus{
		Version: version.Version,
		Network: "tcp",
		Address: "127.0.0.1:7373",
		Port:    7373,
	}, storage.HealthStatus{
		Healthy: true,
		Version: version.Version,
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		cmd.SetArgs([]string{"--json"})
		err := cmd.Execute()
		require.NoError(t, err)
	})

	var parsed statusJSONOutput
	require.NoError(t, json.Unmarshal([]byte(output), &parsed))
	assert.True(t, parsed.Running)
	assert.Equal(t, version.Version, parsed.Daemon.Version)
	assert.Equal(t, "tcp", parsed.Daemon.Network)
	assert.Equal(t, "127.0.0.1:7373", parsed.Daemon.Address)
	assert.Equal(t, 7373, parsed.Daemon.Port)
}

func TestFormatUpdateDrainStatus(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, "update wait (lease 40s)", formatUpdateDrainStatus(storage.DaemonStatus{
		UpdateDraining:       true,
		UpdateDrainPolicy:    "wait",
		UpdateDrainExpiresAt: now.Add(40 * time.Second).Format(time.RFC3339),
	}, now))
	assert.Equal(t, "update interrupt (lease 40s)", formatUpdateDrainStatus(storage.DaemonStatus{
		UpdateDraining:       true,
		UpdateDrainPolicy:    "interrupt",
		UpdateDrainExpiresAt: now.Add(40 * time.Second).Format(time.RFC3339),
	}, now))
	assert.Equal(t, "update recovery (interrupt)", formatUpdateDrainStatus(storage.DaemonStatus{
		UpdateDraining:       true,
		UpdateDrainPolicy:    "interrupt",
		UpdateDrainExpiresAt: now.Add(-time.Second).Format(time.RFC3339),
	}, now))
	assert.Empty(t, formatUpdateDrainStatus(storage.DaemonStatus{}, now))
}

func TestStatusCmdShowsSearchHealthWithoutDegradingDaemon(t *testing.T) {
	backlog := int64(3)
	rate := 1.5
	eta := int64(8)
	md := statusDaemon(t, storage.DaemonStatus{Version: version.Version}, storage.HealthStatus{
		Healthy: true, Version: version.Version,
		Search: &storage.SearchHealth{
			Indexed: 12, MirrorComplete: true, MirrorBacklog: &backlog,
			EmbeddingsConfigured: true, Embedded: 5, Skipped: 2,
			EmbeddingBacklog: 7, VectorState: "unavailable",
			RatePerSecond: &rate, ETASeconds: &eta,
			LastError: "embedding authentication rejected", LastErrorStatus: 401,
			Credential: "rejected", CredentialSource: "env:EMBEDDING_KEY", CredentialReason: "embedding authentication rejected (401)",
		},
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		require.NoError(t, StatusCmd().Execute())
	})

	assert.Contains(t, output, "Health: OK")
	assert.Contains(t, output, "Search:")
	assert.Contains(t, output, "Full-text search: 12 indexed, review index complete, 3 pending")
	assert.Contains(t, output, "Semantic search: unavailable, 5 indexed, 7 pending, 2 skipped, 1.50/s, ETA 8s")
	assert.Contains(t, output, "Error: embedding authentication rejected (HTTP 401)")
	assert.Contains(t, output, "Credential: rejected (env:EMBEDDING_KEY)")
	assert.Contains(t, output, "embedding authentication rejected (401)")
}

func TestStatusCmdJSONIncludesActiveSnoozes(t *testing.T) {
	until := time.Date(2026, 8, 10, 20, 30, 0, 0, time.UTC)
	snooze := storage.AgentHookSnooze{
		RepoName:     "roborev",
		RepoPath:     "/src/roborev",
		WorktreePath: "/worktrees/snooze-status",
		Branch:       "feature/snooze-status",
		SnoozedUntil: until,
	}
	md := statusDaemon(t, map[string]any{
		"version":        version.Version,
		"active_snoozes": []storage.AgentHookSnooze{snooze},
	}, storage.HealthStatus{
		Healthy: true,
		Version: version.Version,
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		cmd.SetArgs([]string{"--json"})
		err := cmd.Execute()
		require.NoError(t, err)
	})

	var parsed struct {
		Daemon struct {
			ActiveSnoozes []storage.AgentHookSnooze `json:"active_snoozes"`
		} `json:"daemon"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &parsed))
	require.Len(t, parsed.Daemon.ActiveSnoozes, 1)
	assert.Equal(t, snooze, parsed.Daemon.ActiveSnoozes[0])
}

func TestStatusCmdShowsActiveSnoozes(t *testing.T) {
	until := time.Date(2026, 8, 10, 20, 30, 0, 0, time.UTC)
	snooze := storage.AgentHookSnooze{
		RepoName:     "roborev",
		RepoPath:     "/src/roborev",
		WorktreePath: "/worktrees/snooze-status",
		Branch:       "feature/snooze-status",
		SnoozedUntil: until,
	}
	md := statusDaemon(t, storage.DaemonStatus{
		Version:       version.Version,
		ActiveSnoozes: []storage.AgentHookSnooze{snooze},
	}, storage.HealthStatus{
		Healthy: true,
		Version: version.Version,
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Active Snoozes:")
	assert.Contains(t, output, "roborev")
	assert.Contains(t, output, "/worktrees/snooze-status")
	assert.Contains(t, output, "feature/snooze-status")
	assert.Contains(t, output, until.Local().Format("Jan 02 15:04 MST"))
}

func TestStatusCmdOmitsActiveSnoozesWhenEmpty(t *testing.T) {
	md := statusDaemon(t, storage.DaemonStatus{
		Version:       version.Version,
		ActiveSnoozes: []storage.AgentHookSnooze{},
	}, storage.HealthStatus{
		Healthy: true,
		Version: version.Version,
	})
	defer md.Close()

	output := clitest.CaptureStdout(t, func() {
		cmd := StatusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.NotContains(t, output, "Active Snoozes:")
}

func TestStatusCmdShowsMissingSearchCredential(t *testing.T) {
	md := statusDaemon(t, storage.DaemonStatus{Version: version.Version}, storage.HealthStatus{Healthy: true, Version: version.Version, Search: &storage.SearchHealth{
		EmbeddingsConfigured: true, VectorState: "unavailable", Credential: "missing", CredentialSource: "env:EMBEDDING_KEY", CredentialReason: "no embedding API key (env EMBEDDING_KEY is unset)",
	}})
	defer md.Close()
	output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
	assert.Contains(t, output, "Health: OK")
	assert.Contains(t, output, "Search: waiting for index counts")
	assert.NotContains(t, output, "0 indexed")
	assert.Contains(t, output, "Credential: missing (env:EMBEDDING_KEY)")
	assert.Contains(t, output, "no embedding API key (env EMBEDDING_KEY is unset)")
}

func TestStatusLeavesOldDaemonRunning(t *testing.T) {
	md := statusDaemon(t, storage.DaemonStatus{Version: "v-old"}, storage.HealthStatus{Healthy: true})
	defer md.Close()
	ep, err := daemonapi.ParseEndpoint(md.Server.URL)
	require.NoError(t, err)
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return &daemonapi.RuntimeInfo{PID: os.Getpid(), Network: ep.Network, Address: ep.Address, Version: "v-old"}, nil
	}
	lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		t.Fatal("status entered upgrade path")
		return nil, nil
	}
	output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
	assert.Contains(t, output, "v-old")
}

func TestStatusWithoutResponsiveDaemon(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			starts, units := clitest.ManagedNoRuntime(t, "example.service")
			old := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = old })
			pid := os.Getpid()
			if !live {
				pid = clitest.ExitedDaemonPID(t)
			}
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
				return []*daemonapi.RuntimeInfo{{PID: pid, Network: "tcp", Address: "127.0.0.1:1"}}, nil
			}
			output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
			if live {
				assert.Contains(t, output, "Daemon: running")
				assert.Contains(t, output, "Status: unavailable")
				assert.NotContains(t, output, "daemon not running")
				assert.Contains(t, output, "roborev doctor")
			} else {
				assert.Contains(t, output, "Daemon: not running")
				assert.Contains(t, output, "example.service")
			}
			assert.Zero(t, *starts)
			assert.Empty(t, *units)
		})
	}
}

// statusDaemon serves status at /api/status and health at /api/health.
func statusDaemon(t *testing.T, status any, health storage.HealthStatus) *clitest.MockDaemon {
	t.Helper()
	return clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			_ = json.NewEncoder(w).Encode(status)
			return true
		},
		Routes: map[string]http.HandlerFunc{"/api/health": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(health)
		}},
	})
}

func TestStatusIgnoredHooks(t *testing.T) {
	repo, global := clitest.SetupIgnoredHooks(t)
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
	defer md.Close()
	repo.WriteNamedHook("post-commit", "#!/bin/sh\nroborev review HEAD\n")
	output := clitest.CaptureStdout(t, func() { require.NoError(t, StatusCmd().Execute()) })
	assert.Contains(t, output, global)
}

func TestStoppedDaemonNamesStartupLog(t *testing.T) {
	testenv.SetDataDir(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "")
	logPath := lifecycle.DaemonStderrLogPath()
	status := func() string {
		return clitest.CaptureStdout(t, func() {
			require.NoError(t, StatusCmd().Execute())
		})
	}

	assert.NotContains(t, status(), "Startup log:", "no log exists yet")

	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte("Error: synthetic startup failure\n"), 0o600))
	assert.Contains(t, status(), "Daemon: not running\nStartup log: "+logPath+"\n")

	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	assert.NotContains(t, status(), "Startup log:", "a service manager holds its daemon's log")
}
