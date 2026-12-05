package kata

import (
	"context"
	"errors"

	"go.kenn.io/roborev/internal/config"
)

// State is the condition of the daemon's Kata connection.
type State string

// Connection states. Ready needs a compatible API schema and the project.
const (
	StateDisabled               State = "disabled"
	StateUnreachable            State = "unreachable"
	StateAuthenticationRequired State = "authentication_required"
	StateIncompatible           State = "incompatible"
	StateProjectNotFound        State = "project_not_found"
	StateReady                  State = "ready"
)

// Status is what EvaluateWith learned about the connection. It carries no
// credential and no endpoint, so it is safe to log and to return from the
// daemon API.
type Status struct {
	State State `json:"state"`
	// Project is the project in effect for the workspace: its binding, else the
	// configured default.
	Project          string `json:"project,omitempty"`
	ServerVersion    string `json:"server_version,omitempty"`
	APISchemaVersion string `json:"api_schema_version,omitempty"`
	Message          string `json:"message"`
	SecurityNote     string `json:"security_note,omitempty"`
}

// SupportsReplies reports the server capability after a successful connection check.
func (s Status) SupportsReplies() bool {
	return s.State == StateReady && schemaAtLeast(s.APISchemaVersion, PublicationAPISchemaVersion)
}

// EvaluateWith checks the connection without writing anything: the server's
// health and API schema, then the project. An empty project is the workspace's
// binding, else the configured default; a named one replaces both. Options
// apply to the client it builds.
func EvaluateWith(ctx context.Context, workdir string, cfg config.KataIntegrationConfig, project string, opts ...APIOption) Status {
	if !cfg.Enabled {
		return Status{State: StateDisabled, Message: "The Kata API connection is disabled; roborev runs the kata CLI."}
	}
	c, err := NewAPIClient(workdir, cfg, opts...)
	if err != nil {
		return statusForError(err, project)
	}
	return c.EvaluateProject(ctx, project)
}

// EvaluateProject checks this client's connection for project, or for the
// workspace's project when it is empty.
func (c *APIClient) EvaluateProject(ctx context.Context, project string) Status {
	result := Status{SecurityNote: c.SecurityNote()}
	_, project, info, err := c.selectProject(ctx, project)
	if errors.Is(err, ErrNoBinding) {
		// Diagnostics still check the connection when no project is selected.
		var serverErr error
		info, serverErr = c.Info(ctx)
		if serverErr != nil {
			err = serverErr
		}
	}
	result.ServerVersion, result.APISchemaVersion = info.Version, info.APISchemaVersion
	result.Project = project
	if err != nil {
		if errors.Is(err, ErrNoBinding) {
			result.State = StateProjectNotFound
			result.Message = "The workspace has no Kata binding and integrations.kata.default_project is not set."
			return result
		}
		return withFacts(statusForError(err, project), result)
	}
	result.State = StateReady
	result.Message = "The Kata connection is ready."
	return result
}

// withFacts keeps the server facts already learned on a classified status.
func withFacts(status, facts Status) Status {
	status.ServerVersion, status.APISchemaVersion = facts.ServerVersion, facts.APISchemaVersion
	status.SecurityNote = facts.SecurityNote
	if status.Project == "" {
		status.Project = facts.Project
	}
	return status
}

func statusForError(err error, project string) Status {
	s := Status{Project: project}
	switch {
	case errors.Is(err, ErrPlatformSecurityLimit):
		s.State = StateIncompatible
		s.Message = "This platform cannot safely use the configured Unix socket endpoint."
		s.SecurityNote = "Socket ownership and mode checks are unavailable here, so the endpoint was refused."
	case errors.Is(err, ErrInsecureEndpoint):
		s.State = StateIncompatible
		s.Message = err.Error()
	case errors.Is(err, ErrAuthenticationRequired):
		s.State = StateAuthenticationRequired
		s.Message = "Kata rejected the credential, or no usable credential is configured."
	case errors.Is(err, ErrProjectNotFound), errors.Is(err, ErrNoBinding), errors.Is(err, ErrInvalidBinding):
		s.State = StateProjectNotFound
		if errors.Is(err, ErrInvalidBinding) {
			s.Message = "The workspace Kata binding is invalid. Check the workspace binding."
		} else {
			s.Message = "The Kata project could not be selected. Check the project name or workspace binding."
		}
	case errors.Is(err, ErrIncompatible), errors.Is(err, ErrInvalidResponse),
		errors.Is(err, ErrRedirect), errors.Is(err, ErrRequestRejected), errors.Is(err, ErrNotFound):
		s.State = StateIncompatible
		s.Message = "The server is reachable or configured but is not a compatible Kata API (needs API schema " + MinAPISchemaVersion + " through " + MaxAPISchemaVersion + ")."
	default:
		s.State = StateUnreachable
		s.Message = "The Kata server is unavailable."
	}
	return s
}
