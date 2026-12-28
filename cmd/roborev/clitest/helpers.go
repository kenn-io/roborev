package clitest

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

// PatchServerAddr safely swaps the global ServerAddr variable and restores it
// when the test completes.
func PatchServerAddr(t *testing.T, newURL string) {
	t.Helper()
	old := lifecycle.ServerAddr
	lifecycle.ServerAddr = newURL
	t.Cleanup(func() { lifecycle.ServerAddr = old })
}

// MustParseEndpoint parses a server URL into a DaemonEndpoint, failing the
// test if parsing fails. Useful for converting httptest.Server.URL to an endpoint.
func MustParseEndpoint(t *testing.T, serverURL string) daemonapi.DaemonEndpoint {
	t.Helper()
	ep, err := daemonapi.ParseEndpoint(serverURL)
	require.NoError(t, err, "parse endpoint %q", serverURL)
	return ep
}

// NewTestCmd creates a cobra.Command with output captured to the returned buffer.
func NewTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	return cmd, &buf
}

func UUID(label string) uuid.UUID {
	sum := sha256.Sum256([]byte(label))
	var id uuid.UUID
	copy(id[:], sum[:len(id)])
	return id
}

func UUIDPtr(label string) *uuid.UUID {
	return new(UUID(label))
}

func UUIDText(label string) string {
	text, _ := UUID(label).MarshalText()
	return string(text)
}

func AssertContains(t *testing.T, s, substr, msg string) {
	t.Helper()
	require.Contains(t, s, substr, "%s: expected string to contain %q\nDocument content:\n%s", msg, substr, s)
}

func MarkIncompletePanel(r *storage.Review) {
	r.Job.JobType = storage.JobTypeSynthesis
	r.VerdictBool = new(0)
	r.StructuredOutput = storage.StructuredOutput{"schema_version": 4, "summary": "Incomplete", "verdict": "pass", "findings": []any{}}
}

func GrammarCommand(t *testing.T, root *cobra.Command, path string) *cobra.Command {
	t.Helper()
	cmd, rest, err := root.Find(strings.Fields(path))
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, "roborev "+path, cmd.CommandPath())
	return cmd
}
