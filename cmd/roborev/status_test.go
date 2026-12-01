package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
)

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
		runtime            daemon.RuntimeInfo
		jsonMode           bool
		wantLine           string
		wantWebURL         string
		wantDisabledReason string
	}{
		{
			name:     "text shows web UI URL",
			runtime:  daemon.RuntimeInfo{WebOrigin: "https://reviews.example.com"},
			wantLine: "Web UI: https://reviews.example.com\n",
		},
		{
			name:     "text shows unavailable web UI",
			runtime:  daemon.RuntimeInfo{},
			wantLine: "Web UI: unavailable\n",
		},
		{
			name:     "text explains web disabled reason",
			runtime:  daemon.RuntimeInfo{WebDisabledReason: daemon.WebDisabledReasonMissingAssets},
			wantLine: "Web UI: disabled (this build has no embedded web assets; reinstall from an official release)\n",
		},
		{
			name:     "json includes empty web_url when unavailable",
			runtime:  daemon.RuntimeInfo{},
			jsonMode: true,
		},
		{
			name:               "json includes web_disabled_reason",
			runtime:            daemon.RuntimeInfo{WebDisabledReason: daemon.WebDisabledReasonConfig},
			jsonMode:           true,
			wantDisabledReason: daemon.WebDisabledReasonConfig,
		},
		{
			name:       "json includes web_url",
			runtime:    daemon.RuntimeInfo{WebOrigin: "https://reviews.example.com"},
			jsonMode:   true,
			wantWebURL: "https://reviews.example.com",
		},
		{
			name: "json includes prefixed web_url",
			runtime: daemon.RuntimeInfo{
				WebOrigin:   "https://reviews.example.com",
				WebBasePath: "/roborev-ci",
			},
			jsonMode:   true,
			wantWebURL: "https://reviews.example.com/roborev-ci/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := NewMockDaemon(t, MockRefineHooks{})
			defer md.Close()

			rt := tc.runtime
			withStatusWebRuntime(t, func() (*daemon.RuntimeInfo, error) {
				return &rt, nil
			})

			output := captureStdout(t, func() {
				cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{})
	defer md.Close()

	withStatusWebRuntime(t, func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil
	})

	output := captureStdout(t, func() {
		cmd := daemonCmd()
		cmd.SetArgs([]string{"status"})
		require.NoError(t, cmd.Execute())
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Web UI: https://reviews.example.com\n")
}

func withStatusWebRuntime(t *testing.T, discover func() (*daemon.RuntimeInfo, error)) {
	t.Helper()
	original := statusDiscover
	statusDiscover = discover
	t.Cleanup(func() { statusDiscover = original })
}

func TestStatusCmdReportsAccessDeniedAsSandboxRestriction(t *testing.T) {
	origEnsure := statusEnsureDaemon
	statusEnsureDaemon = func() error { return daemon.ErrDaemonAccessDenied }
	t.Cleanup(func() { statusEnsureDaemon = origEnsure })

	output := captureStdout(t, func() {
		cmd := statusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: status unavailable")
	assert.Contains(t, output, "Web UI: unavailable")
	assert.Contains(t, output, "sandbox")
	assert.Contains(t, output, "loopback or Unix socket")
	assert.NotContains(t, output, "Daemon: not running")
	assert.NotContains(t, output, "Start with: roborev daemon start")
}

func TestStatusCmdJSONReportsAccessDeniedAsRunning(t *testing.T) {
	origEnsure := statusEnsureDaemon
	statusEnsureDaemon = func() error { return daemon.ErrDaemonAccessDenied }
	t.Cleanup(func() { statusEnsureDaemon = origEnsure })

	output := captureStdout(t, func() {
		cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			<-r.Context().Done()
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Status: unavailable")
	assert.NotContains(t, output, "Daemon: not running")
}

func TestStatusCmdReportsHTTPErrorAsUnavailable(t *testing.T) {
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"detail": "snooze status unavailable",
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.Contains(t, output, "Daemon: running")
	assert.Contains(t, output, "Status: unavailable")
	assert.Contains(t, output, "500 Internal Server Error")
	assert.NotContains(t, output, "Jobs:")
}

func TestStatusCmdJSONReportsHTTPErrorAsUnavailable(t *testing.T) {
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"detail": "snooze status unavailable",
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{
				Version: version.Version,
				Network: "tcp",
				Address: "127.0.0.1:7373",
				Port:    7373,
			})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{
				Healthy: true,
				Version: version.Version,
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{Version: version.Version})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{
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
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		require.NoError(t, statusCmd().Execute())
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":        version.Version,
				"active_snoozes": []storage.AgentHookSnooze{snooze},
			})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{
				Healthy: true,
				Version: version.Version,
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{
				Version:       version.Version,
				ActiveSnoozes: []storage.AgentHookSnooze{snooze},
			})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{
				Healthy: true,
				Version: version.Version,
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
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
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{
				Version:       version.Version,
				ActiveSnoozes: []storage.AgentHookSnooze{},
			})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{
				Healthy: true,
				Version: version.Version,
			})
			return true
		},
	})
	defer md.Close()

	output := captureStdout(t, func() {
		cmd := statusCmd()
		err := cmd.Execute()
		require.NoError(t, err)
	})

	assert.NotContains(t, output, "Active Snoozes:")
}

func TestStatusCmdShowsMissingSearchCredential(t *testing.T) {
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{Version: version.Version})
			return true
		},
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			if r.URL.Path != "/api/health" {
				return false
			}
			_ = json.NewEncoder(w).Encode(storage.HealthStatus{Healthy: true, Version: version.Version, Search: &storage.SearchHealth{
				EmbeddingsConfigured: true, VectorState: "unavailable", Credential: "missing", CredentialSource: "env:EMBEDDING_KEY", CredentialReason: "no embedding API key (env EMBEDDING_KEY is unset)",
			}})
			return true
		},
	})
	defer md.Close()
	output := captureStdout(t, func() { require.NoError(t, statusCmd().Execute()) })
	assert.Contains(t, output, "Health: OK")
	assert.Contains(t, output, "Credential: missing (env:EMBEDDING_KEY)")
	assert.Contains(t, output, "no embedding API key (env EMBEDDING_KEY is unset)")
}

func TestStatusManagedRecoveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		responsive, lockFailure   bool
		exited                    bool
		webOrigin, disabledReason string
	}{
		{name: "responsive after drain failure", responsive: true, webOrigin: "https://reviews.example.com"},
		{name: "responsive after recovery lock failure", responsive: true, lockFailure: true, disabledReason: daemon.WebDisabledReasonConfig},
		{name: "absent after recovery lock failure", lockFailure: true, exited: true},
		{name: "unresponsive live process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubServiceRecovery(t)
			oldEnsure, oldAddr, oldParsed := statusEnsureDaemon, serverAddr, parsedServerEndpoint
			serverAddr, parsedServerEndpoint = "", nil
			t.Cleanup(func() { statusEnsureDaemon, serverAddr, parsedServerEndpoint = oldEnsure, oldAddr, oldParsed })
			pid := os.Getpid()
			if tc.exited {
				pid = exitedDaemonPID(t)
			}
			runtime := &daemon.RuntimeInfo{PID: pid, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1", WebOrigin: tc.webOrigin, WebDisabledReason: tc.disabledReason}
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
				if tc.responsive {
					return nil, nil
				}
				return []*daemon.RuntimeInfo{runtime}, nil
			}
			withStatusWebRuntime(t, func() (*daemon.RuntimeInfo, error) {
				if tc.responsive {
					return runtime, nil
				}
				return nil, os.ErrNotExist
			})
			original := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
			findDaemonService = func(context.Context, int) (*daemonService, error) { return nil, nil }
			var recoveryErr error
			if tc.lockFailure {
				// A data directory that is a file makes the start lock unusable.
				dataDir := os.Getenv("ROBOREV_DATA_DIR")
				blocked := filepath.Join(t.TempDir(), "file")
				require.NoError(t, os.WriteFile(blocked, nil, 0o600))
				t.Setenv("ROBOREV_DATA_DIR", blocked)
				recoveryErr = recoverDaemon(original, nil, false)
				t.Setenv("ROBOREV_DATA_DIR", dataDir)
			}
			cause := "drain rejected"
			statusEnsureDaemon = func() error {
				if tc.lockFailure {
					return recoveryErr
				}
				return &managedRecoveryError{"fixture.service", errors.New(cause)}
			}
			cmd := statusCmd()
			cmd.SetArgs([]string{"--json"})
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			stdout := captureStdout(t, func() { require.NoError(t, cmd.Execute()) })
			var result statusJSONResult
			require.NoError(t, json.Unmarshal([]byte(stdout), &result))
			assert.Equal(t, !tc.exited, result.Running, "running must reflect process liveness after recovery fails")
			if tc.lockFailure {
				assert.Contains(t, result.Error, "wait for daemon recovery lock")
			} else {
				assert.Contains(t, result.Error, "fixture.service")
				assert.Contains(t, result.Error, cause)
			}
			assert.Equal(t, tc.webOrigin, result.WebURL)
			assert.Equal(t, tc.disabledReason, result.WebDisabledReason)
			assert.Nil(t, result.Daemon)
			assert.Empty(t, stderr.String())
			textCmd := statusCmd()
			var textErr error
			output := captureStdout(t, func() { textErr = textCmd.Execute() })
			require.NoError(t, textErr)
			state := "not running"
			if !tc.exited {
				state = "running"
			}
			assert.Contains(t, output, "Daemon: "+state+"\n")
			assert.Contains(t, output, "Status: unavailable: ")
			if tc.webOrigin != "" {
				assert.Contains(t, output, "Web UI: https://reviews.example.com\n")
			}
			if tc.disabledReason != "" {
				assert.Contains(t, output, "Web UI: disabled ([web] enabled = false)\n")
			}
			if tc.lockFailure {
				assert.Contains(t, output, "wait for daemon recovery lock")
			} else {
				assert.Contains(t, output, cause)
			}
		})
	}
}

func TestStatusCmdShowsLimitWait(t *testing.T) {
	until := time.Now().Add(time.Minute)
	since := time.Now().Add(-2 * time.Hour)
	timeFormat := "3:04 PM"
	if until.Day() != time.Now().Day() {
		timeFormat = "Jan 2 3:04 PM"
	}
	md := NewMockDaemon(t, MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			_ = json.NewEncoder(w).Encode(storage.DaemonStatus{Version: version.Version})
			return true
		},
		OnGetJobs: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
			jobs := make([]storage.ReviewJob, 13)
			if r.URL.Query().Get("status") == "queued" {
				assert.Equal(t, "0", r.URL.Query().Get("limit"))
				assert.Equal(t, "true", r.URL.Query().Get("include_panel_members"))
				jobs = make([]storage.ReviewJob, 60)
				for i := range jobs {
					jobs[i] = storage.ReviewJob{ID: int64(i + 1), GitRef: "abcdef012345", RepoName: "a-very-long-repository-name", Status: storage.JobStatusQueued, Agent: "claude-code", Error: "quota: limit", RetryNotBefore: &until, LimitWaitSince: &since}
				}
				jobs = append(jobs, storage.ReviewJob{Status: storage.JobStatusQueued, Agent: "test", Error: "unknown", RetryNotBefore: &until})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
			return true
		},
	})
	defer md.Close()
	output := captureStdout(t, func() { require.NoError(t, statusCmd().Execute()) })
	assert.Contains(t, output, "waiting: claude quota until "+until.Format(timeFormat))
	assert.Contains(t, output, "waiting 2h0m0s")
	assert.Equal(t, 60, strings.Count(output, "quota until"))
	assert.Contains(t, output, "60")
	assert.NotContains(t, output, "waiting: test")
	for line := range strings.SplitSeq(output, "\n") {
		if strings.Contains(line, "quota until") {
			assert.LessOrEqual(t, strings.Index(line, until.Format(timeFormat))+len(until.Format(timeFormat)), 80)
			assert.LessOrEqual(t, strings.Index(line, "waiting 2h0m0s")+len("waiting 2h0m0s"), 80)
			assert.Contains(t, line, "waiting 2h0m0s")
		}
	}
}
