package kata

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBinding(t *testing.T) {
	parent := "[project]\nname = \"parentproj\"\n"
	committed := "[project]\nname = \"committed\"\n"
	tests := []struct {
		name, workdir, wantProject string
		files                      map[string]string
		wantNoBind, wantErr        bool
	}{
		{name: "reads kata toml", files: map[string]string{".kata.toml": "version = 1\n[project]\nname = \"myproj\"\n"}, wantProject: "myproj"},
		{name: "walks up", files: map[string]string{".kata.toml": parent}, workdir: filepath.Join("a", "b"), wantProject: "parentproj"},
		{name: "no binding", wantNoBind: true},
		{name: "empty name keeps walking", files: map[string]string{".kata.toml": parent, filepath.Join("child", ".kata.toml"): "[project]\n"}, workdir: "child", wantProject: "parentproj"},
		{name: "malformed toml stops", files: map[string]string{".kata.toml": parent, filepath.Join("child", ".kata.toml"): "this is not valid toml ===\n"}, workdir: "child", wantErr: true},
		{name: "local toml overrides", files: map[string]string{".kata.toml": committed, ".kata.local.toml": "[project]\nname = \"local\"\n"}, wantProject: "local"},
		{name: "local server only falls through", files: map[string]string{".kata.toml": committed, ".kata.local.toml": "[server]\nurl = \"http://x\"\n"}, wantProject: "committed"},
		{name: "malformed local toml stops", files: map[string]string{".kata.toml": parent, filepath.Join("child", ".kata.local.toml"): "this is not valid toml ===\n"}, workdir: "child", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tc.files {
				full := filepath.Join(root, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
			}
			workdir := filepath.Join(root, tc.workdir)
			require.NoError(t, os.MkdirAll(workdir, 0o755))
			b, err := NewCLIClient(workdir).Binding(t.Context())
			switch {
			case tc.wantNoBind:
				require.ErrorIs(t, err, ErrNoBinding)
			case tc.wantErr:
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrNoBinding)
				assert.Empty(t, b.Project)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.wantProject, b.Project)
			}
		})
	}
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
	assert.Equal(t, []string{"list", "--json", "--status", "open", "--limit", "0"}, *args)
}

func TestListDefaultsStatusOpen(t *testing.T) {
	c, args := stubClient(`{"issues":[]}`, nil)
	_, err := c.List(t.Context(), ListOpts{})
	require.NoError(t, err)
	assert.Equal(t, []string{"list", "--json", "--status", "open", "--limit", "0"}, *args)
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

// An explicit environment replaces the caller's routing and identity; nil
// alone preserves legacy process-environment inheritance.
func TestBuildKataCmdEnvironmentSelection(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"explicit nil", nil},
		{"explicit empty", []string{}},
		{"explicit entries", []string{"KATA_HOME=/disposable", "PATH=/bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workdir := t.TempDir()
			c := NewCLIClientWithEnv(workdir, tc.env)
			cmd := buildKataCmd(t.Context(), c, []string{"list"}, nil)
			assert.Equal(t, tc.env, cmd.Env)
		})
	}
}
