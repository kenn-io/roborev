package kata

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBindingReadsKataToml(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"),
		[]byte("version = 1\n[project]\nname = \"myproj\"\n"), 0o644))

	c := NewCLIClient(dir)
	b, err := c.Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "myproj", b.Project)
}

func TestBindingWalksUp(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"),
		[]byte("[project]\nname = \"parentproj\"\n"), 0o644))
	child := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(child, 0o755))

	b, err := NewCLIClient(child).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "parentproj", b.Project)
}

func TestBindingNoBinding(t *testing.T) {
	_, err := NewCLIClient(t.TempDir()).Binding(t.Context())
	assert.ErrorIs(t, err, ErrNoBinding)
}

func TestBindingEmptyNameKeepsWalking(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"),
		[]byte("[project]\nname = \"parentproj\"\n"), 0o644))
	child := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(child, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(child, ".kata.toml"),
		[]byte("[project]\n"), 0o644)) // present but no name

	b, err := NewCLIClient(child).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "parentproj", b.Project)
}

func TestBindingMalformedTomlStops(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"),
		[]byte("[project]\nname = \"parentproj\"\n"), 0o644))
	child := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(child, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(child, ".kata.toml"),
		[]byte("this is not valid toml ===\n"), 0o644))

	b, err := NewCLIClient(child).Binding(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNoBinding)
	assert.Empty(t, b.Project)
}

func TestBindingLocalTomlOverrides(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"),
		[]byte("[project]\nname = \"committed\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte("[project]\nname = \"local\"\n"), 0o644))

	b, err := NewCLIClient(dir).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "local", b.Project)
}

func TestBindingLocalServerOnlyFallsThrough(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"),
		[]byte("[project]\nname = \"committed\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"),
		[]byte("[server]\nurl = \"http://x\"\n"), 0o644))

	b, err := NewCLIClient(dir).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "committed", b.Project)
}

func TestBindingMalformedLocalTomlStops(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"),
		[]byte("[project]\nname = \"parentproj\"\n"), 0o644))
	child := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(child, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(child, ".kata.local.toml"),
		[]byte("this is not valid toml ===\n"), 0o644))

	b, err := NewCLIClient(child).Binding(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNoBinding)
	assert.Empty(t, b.Project)
}

// stubClient returns a CLIClient whose exec is replaced by a canned response.
func stubClient(out string, err error) (*CLIClient, *[]string) {
	var gotArgs []string
	c := NewCLIClient("")
	c.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
		gotArgs = args
		return []byte(out), err
	}
	return c, &gotArgs
}

func TestListParsesEnvelope(t *testing.T) {
	c, args := stubClient(`{"kata_api_version":1,"issues":[
		{"short_id":"abc4","qualified_id":"myproj#abc4","title":"T1","body":"B1","status":"open","labels":["x"]},
		{"short_id":"def5","title":"T2","body":"B2","status":"open"}]}`, nil)

	issues, err := c.List(t.Context(), ListOpts{Status: "open"})
	require.NoError(t, err)
	require.Len(t, issues, 2)
	assert.Equal(t, "abc4", issues[0].ShortID)
	assert.Equal(t, "myproj#abc4", issues[0].QualifiedID)
	assert.Equal(t, "B1", issues[0].Body)
	assert.Equal(t, []string{"x"}, issues[0].Labels)
	assert.Equal(t, []string{"list", "--json", "--status", "open"}, *args)
}

func TestListDefaultsStatusOpen(t *testing.T) {
	c, args := stubClient(`{"issues":[]}`, nil)
	_, err := c.List(t.Context(), ListOpts{})
	require.NoError(t, err)
	assert.Equal(t, []string{"list", "--json", "--status", "open"}, *args)
}

func TestShowParsesEnvelope(t *testing.T) {
	c, args := stubClient(`{"kata_api_version":1,"issue":
		{"short_id":"abc4","title":"Task","body":"Do the thing","status":"open"},
		"labels":[{"label":"bug"},{"label":"p1"}]}`, nil)

	iss, err := c.Show(t.Context(), "abc4")
	require.NoError(t, err)
	assert.Equal(t, "Task", iss.Title)
	assert.Equal(t, "Do the thing", iss.Body)
	assert.Equal(t, []string{"bug", "p1"}, iss.Labels)
	assert.Equal(t, []string{"show", "abc4", "--json"}, *args)
}

func TestShowNoLabels(t *testing.T) {
	c, _ := stubClient(`{"kata_api_version":1,"issue":
		{"short_id":"abc4","title":"Task","status":"open"}}`, nil)

	iss, err := c.Show(t.Context(), "abc4")
	require.NoError(t, err)
	assert.Empty(t, iss.Labels)
}

func TestShowUsesProjectQualifiedLinkDirection(t *testing.T) {
	workdir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".kata.toml"),
		[]byte("[project]\nname = \"current\"\n"), 0o600))
	c, _ := stubClient(`{"issue":{"short_id":"same","title":"Current"},"links":[
		{"type":"blocks","from":{"short_id":"same","project":"other","qualified_id":"other#same"},
		 "to":{"short_id":"same","project":"current","qualified_id":"current#same"}}]}`, nil)
	c.workdir = workdir

	issue, err := c.Show(t.Context(), "same")
	require.NoError(t, err)
	require.Len(t, issue.BlockedBy, 1)
	assert.Equal(t, "other#same", issue.BlockedBy[0].QualifiedID)
	assert.Empty(t, issue.Blocks)
}

func TestCreateParsesEnvelopeAndArgs(t *testing.T) {
	c, args := stubClient(`{"kata_api_version":1,"issue":{"short_id":"zzz9"},"changed":true,"reused":true}`, nil)
	p := 2
	res, err := c.Create(t.Context(), CreateReq{
		Title: "title", Body: "body", Project: "myproj",
		Labels: []string{"roborev", "review-finding"}, Priority: &p,
		IdempotencyKey: "roborev:7:review.completed:sha",
	})
	require.NoError(t, err)
	assert.Equal(t, "zzz9", res.ShortID)
	assert.True(t, res.Reused)
	assert.Equal(t, []string{
		"create", "title", "--json", "--body-stdin",
		"--project", "myproj",
		"--label", "roborev", "--label", "review-finding",
		"--priority", "2",
		"--idempotency-key", "roborev:7:review.completed:sha",
	}, *args)
}

func TestCreateReusedAbsentMeansFalse(t *testing.T) {
	c, _ := stubClient(`{"issue":{"short_id":"zzz9"},"changed":true}`, nil)
	res, err := c.Create(t.Context(), CreateReq{Title: "t"})
	require.NoError(t, err)
	assert.False(t, res.Reused)
}

func TestListPropagatesError(t *testing.T) {
	c, _ := stubClient("", ErrUnavailable)
	_, err := c.List(t.Context(), ListOpts{})
	assert.ErrorIs(t, err, ErrUnavailable)
}

func TestCreateZeroPriorityEmitted(t *testing.T) {
	c, args := stubClient(`{"issue":{"short_id":"z0"}}`, nil)
	p0 := 0
	_, err := c.Create(t.Context(), CreateReq{Title: "t", Priority: &p0})
	require.NoError(t, err)
	assert.Contains(t, *args, "--priority")
	assert.Contains(t, *args, "0")
}

// TestRealRunStopsWaitingForChildOutput checks a subprocess retaining stdout after cancellation.
func TestRealRunStopsWaitingForChildOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script required")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "kata")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 10 &\necho $! > \""+pidFile+"\"\nwait\n"), 0o700))
	//nolint:kennlint // deadlinetest: an external process must hold stdout across cancellation
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c := NewCLIClient(dir)
	c.bin = script
	done := make(chan error, 1)
	go func() { _, err := realRun(ctx, c, []string{"list"}, nil); done <- err }()
	select {
	case err := <-done:
		require.FileExists(t, pidFile)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(4 * time.Second):
		t.Fatal("kata command retained its output pipe")
	}
}

func TestRealRunCommandTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script required")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "kata")
	pidFile := filepath.Join(dir, "child.pid")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 5 &\necho $! > \""+pidFile+"\"\nwait\n"), 0o700))
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil {
				process, err := os.FindProcess(pid)
				if err == nil {
					_ = process.Kill()
				}
			}
		}
	})
	c := NewCLIClient(dir)
	c.bin = script
	//nolint:kennlint // deadlinetest: this test exercises a real subprocess deadline
	c.CommandTimeout = 200 * time.Millisecond
	_, err := realRun(t.Context(), c, []string{"list"}, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "kata list: gave up after 200ms")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 1\n"), 0o700))
	c.CommandTimeout = 0
	_, err = realRun(t.Context(), c, []string{"list"}, nil)
	require.NoError(t, err)
}
