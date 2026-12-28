// Package jobtest holds fixtures for tests that run review jobs: stub agents,
// recorded GitHub calls and agent usage logs.
package jobtest

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	googlegithub "github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/require"
)

func InstallFakeGHAuthToken(t *testing.T, token string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping fake gh helper on Windows")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "gh")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"token\" ]; then\n  printf '%s\\n' " + "'" + token + "'\n  exit 0\nfi\nexit 1\n"
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type CapturedComment struct {
	Repo string
	PR   int
	Body string
}

type CapturedStatus struct {
	Repo, SHA, State, Desc string
}

type CapturedSkippedCheck struct {
	Repo, SHA, Summary string
}

type JobSpec struct {
	Agent                 string
	ReviewType            string
	Status                string // "done", "failed", "canceled", "running", "queued"
	Output                string
	Error                 string
	PanelMemberConfigJSON string
	NonVoting             bool
}

func GitHubError(status int, message string) error {
	return &googlegithub.ErrorResponse{Response: &http.Response{StatusCode: status}, Message: message}
}

func GitHubIntegrationDenied() error {
	return GitHubError(http.StatusForbidden, "Resource not accessible by integration")
}
