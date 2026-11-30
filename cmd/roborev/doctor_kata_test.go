package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/testutil"
)

func kataDoctorEnv(t *testing.T, local config.KataIntegrationConfig, status daemon.DoctorKataConnection) *doctorEnv {
	t.Helper()
	return &doctorEnv{
		ctx:          t.Context(),
		global:       &config.Config{Integrations: config.IntegrationsConfig{Kata: local}},
		ping:         &daemon.PingInfo{OK: true},
		daemonAgents: &doctorDaemonAgents{KataConnection: &status},
	}
}

func readyKata() daemon.DoctorKataConnection {
	return daemon.DoctorKataConnection{
		Enabled: true, State: "ready", Project: "reviews", DefaultProject: "reviews",
		SupportsReplies: true, ServerVersion: "v0.19.0", APISchemaVersion: "0.28.0", Message: "The Kata connection is ready.",
	}
}

func assertNoKataDoctorChecks(t *testing.T, checks []doctorCheck) {
	t.Helper()
	for _, check := range checks {
		assert.False(t, strings.HasPrefix(check.ID, "integrations.kata"), "%+v", check)
	}
}

func TestDoctorKataStatesFromTheDaemon(t *testing.T) {
	ready := readyKata()
	withState := func(state, message string) daemon.DoctorKataConnection {
		s := readyKata()
		s.State, s.Message = state, message
		return s
	}
	tests := []struct {
		name       string
		status     daemon.DoctorKataConnection
		wantStatus doctorStatus
		wantIn     []string
		wantFix    string
	}{
		{"ready", ready, doctorOK, []string{`project "reviews"`, "v0.19.0", "server stores typed replies"}, ""},
		{"older server", func() daemon.KataStatusBody {
			s := ready
			s.SupportsReplies = false
			s.APISchemaVersion = "0.27.0"
			return s
		}(), doctorInfo, []string{"server does not store typed replies", "0.27.0"}, "upgrade Kata"},
		{"unreachable", withState("unreachable", "The Kata server is unavailable."), doctorWarn, []string{"The Kata server is unavailable."}, "endpoint"},
		{"authentication required", withState("authentication_required", "Kata rejected the credential."), doctorWarn, []string{"Kata rejected the credential."}, "api_key_file"},
		{"incompatible", withState("incompatible", "not a compatible Kata API"), doctorWarn, []string{"not a compatible Kata API"}, kata.MinAPISchemaVersion},
		{"project not found", withState("project_not_found", "The Kata project was not found on the server."), doctorWarn, []string{"The Kata project was not found on the server.", `project: "reviews"`}, "default_project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := kataDoctorEnv(t, config.KataIntegrationConfig{Enabled: true}, tt.status)
			got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.kata")
			assert.Equal(t, tt.wantStatus, got.Status)
			assert.Equal(t, "integrations", got.Category)
			if tt.status.State != "ready" {
				assert.Equal(t, tt.status.Message, got.Summary)
				assert.NotContains(t, got.Details, tt.status.Message)
			}
			text := got.Summary + " " + strings.Join(got.Details, " ")
			for _, want := range tt.wantIn {
				assert.Contains(t, text, want)
			}
			if tt.status.State == "project_not_found" {
				assert.Contains(t, got.Fix, "version-1 .kata.toml")
				assert.NotContains(t, got.Fix, ".kata.local.toml")
			}
			if tt.wantFix == "" {
				assert.Empty(t, got.Fix)
			} else {
				assert.Contains(t, got.Fix, tt.wantFix)
			}
		})
	}
}

func TestDoctorKataLocalAndDaemonAvailability(t *testing.T) {
	t.Run("DoctorKataIsQuietWhenNothingEnablesIt", func(t *testing.T) {
		off := daemon.DoctorKataConnection{State: "disabled", Message: "disabled"}
		env := kataDoctorEnv(t, config.KataIntegrationConfig{}, off)
		assertNoKataDoctorChecks(t, checkDoctorIntegrations(env))

		env.daemonAgents.KataConnection = nil // an older daemon: no status at all
		assertNoKataDoctorChecks(t, checkDoctorIntegrations(env))
	})
	t.Run("DoctorKataMismatchBetweenConfigAndDaemon", func(t *testing.T) {
		env := kataDoctorEnv(t, config.KataIntegrationConfig{Enabled: true}, daemon.DoctorKataConnection{State: "disabled", Message: "disabled"})
		got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.kata")
		assert.Equal(t, doctorWarn, got.Status)
		assert.Contains(t, got.Summary, "daemon has it disabled")

		env.daemonAgents, env.daemonAgentsErr = nil, assert.AnError
		got = findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.kata")
		assert.Equal(t, doctorInfo, got.Status)
		assert.Contains(t, got.Summary, "could not be read")
		assert.Equal(t, []string{assert.AnError.Error()}, got.Details)
	})
	t.Run("DoctorKataWhenTheDaemonCannotBeAsked", func(t *testing.T) {
		env := kataDoctorEnv(t, config.KataIntegrationConfig{Enabled: true, DefaultProject: "reviews"}, daemon.DoctorKataConnection{})
		env.daemonAgents, env.ping, env.pingErr = nil, nil, assert.AnError
		got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.kata")
		assert.Equal(t, doctorInfo, got.Status)
		assert.Contains(t, got.Summary, "checked when the daemon is running")

		env.global.Integrations.Kata.Enabled = false
		assertNoKataDoctorChecks(t, checkDoctorIntegrations(env))
	})
}

// The daemon talks to Kata itself, so a kata hook does not need the kata CLI.
func TestDoctorKataHookDoesNotNeedTheCLIWhenTheConnectionIsOn(t *testing.T) {
	hooks := []config.HookConfig{{Event: "review.failed", Type: "kata"}}
	env := kataDoctorEnv(t, config.KataIntegrationConfig{Enabled: true}, readyKata())
	env.global.Hooks = hooks
	checks := checkDoctorIntegrations(env)
	for _, c := range checks {
		assert.NotEqual(t, "integrations.hooks", c.ID, "%+v", c)
	}

	env.daemonAgents.KataConnection = &daemon.DoctorKataConnection{State: "disabled"}
	env.global.Integrations.Kata.Enabled = false
	env.daemonAgents.HookTools = []agent.Diagnosis{{Name: "kata", Command: "kata", Error: "not found"}}
	got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.hooks")
	assert.Contains(t, got.Details[0], "the kata CLI is not on the daemon's PATH")
}

func TestDoctorKataReportNeverCarriesTheCredentialOrEndpoint(t *testing.T) {
	const secret = "synthetic-kata-secret-9f3a"
	local := config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.internal.example", APIKey: secret}
	for _, status := range []daemon.DoctorKataConnection{readyKata(), {Enabled: true, State: "authentication_required", Message: "Kata rejected the credential."}} {
		env := kataDoctorEnv(t, local, status)
		report := doctorReport{Checks: checkDoctorIntegrations(env)}
		var human strings.Builder
		renderDoctorReport(&human, report)
		encoded, err := json.Marshal(report)
		require.NoError(t, err)
		for _, text := range []string{human.String(), string(encoded)} {
			assert.NotContains(t, text, secret)
			assert.NotContains(t, text, "kata.internal.example")
		}
	}
}

// Doctor reads the connection from a running daemon: the project a hook files
// into for this repository and the server it reached.
func TestDoctorReadsTheKataConnectionFromTheDaemon(t *testing.T) {
	fake := katafake.New(t)
	fake.AddProject(9, "feature")
	fake.RegisterAlias("code.example/team/feature", 9)
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", "https://code.example/team/feature.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"feature\"\n")

	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.Integrations.Kata = config.KataIntegrationConfig{
		Enabled: true, Endpoint: fake.URL(), APIKey: "synthetic-daemon-only-credential", DefaultProject: "reviews",
	}
	srv := daemon.NewServer(testutil.OpenTestDB(t), cfg, "")
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	ep, err := daemon.ParseEndpoint(ts.URL)
	require.NoError(t, err)

	env := loadDoctorEnv(t.Context(), repo.Root, struct{ doctorDaemon }{newDoctorDaemon(ep)})
	require.NoError(t, env.daemonAgentsErr)
	got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.kata")
	assert.Equal(t, doctorOK, got.Status, got.Summary)
	assert.Contains(t, got.Summary, `project "feature"`)
	assert.Contains(t, got.Summary, "v0.19.0")
}
