package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/sandbox"
)

// CodexSandbox connects an isolated job to the nono credential route.
type CodexSandbox struct {
	Job      sandbox.Job
	Upstream string
	LogDir   string
	Label    string
}

// WithSandbox returns a copy configured to run inside the job's nono sandbox.
func (a *CodexAgent) WithSandbox(s *CodexSandbox) *CodexAgent {
	return cloneAgent(a, func(c *CodexAgent) {
		c.sandbox = s
		c.omitThreadSource = true
	})
}

// schemaDir places the review schema where a sandboxed Codex can read it.
func (a *CodexAgent) schemaDir() string {
	if a.sandbox == nil {
		return ""
	}
	return a.sandbox.Job.WorkDir
}

func (s *CodexSandbox) prepare(repoPath string) (sandbox.Job, func(), error) {
	job := s.Job
	workDir, err := sandbox.ResolvePath(job.WorkDir)
	if err != nil {
		return job, nil, fmt.Errorf("resolve sandbox work dir: %w", err)
	}
	repo, err := sandbox.ResolvePath(repoPath)
	if err != nil {
		return job, nil, fmt.Errorf("resolve sandbox repo: %w", err)
	}
	rel, err := filepath.Rel(workDir, repo)
	allowed := err == nil && filepath.IsLocal(rel)
	for _, path := range job.ReadPaths {
		readPath, err := sandbox.ResolvePath(path)
		if err != nil {
			return job, nil, fmt.Errorf("resolve sandbox read path: %w", err)
		}
		rel, err := filepath.Rel(readPath, repo)
		if err == nil && filepath.IsLocal(rel) {
			allowed = true
		}
	}
	if !allowed {
		return job, nil, fmt.Errorf("sandbox repo must be inside job work dir or a read path")
	}
	job.WorkDir = workDir
	if _, err := os.Stat("/etc/codex"); err == nil {
		job.ReadPaths = append(append([]string{}, job.ReadPaths...), "/etc/codex")
	} else if !os.IsNotExist(err) {
		return job, nil, fmt.Errorf("stat Codex system config: %w", err)
	}
	hostHome, err := config.CodexHomeDir()
	if err != nil {
		return job, nil, err
	}
	hostHome, err = sandbox.ResolvePath(hostHome)
	if err != nil {
		return job, nil, fmt.Errorf("resolve Codex login path: %w", err)
	}
	login := filepath.Join(hostHome, "auth.json")
	job.DenyReadPaths = append(append([]string{}, job.DenyReadPaths...), login)
	upstream, credential, err := codexLoginRoute(login)
	if err != nil {
		return job, nil, err
	}
	if s.Upstream != "" {
		upstream = s.Upstream
	}
	job.Route = sandbox.Route{
		Name: "codex", Upstream: upstream, Path: "/responses", EnvVar: "CODEX_PHANTOM",
		Capture: []string{"/usr/bin/python3", "-I", "-c", `import json,sys; print(json.load(open(sys.argv[1]))` + credential + `)`, login},
	}
	home, err := os.MkdirTemp(job.WorkDir, ".codex-home-")
	if err != nil {
		return job, nil, fmt.Errorf("create sandbox Codex home: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(home) }
	if s.LogDir != "" {
		logs, err := s.keepSessions(home)
		if err != nil {
			cleanup()
			return job, nil, err
		}
		job.WritePaths = append(append([]string{}, job.WritePaths...), logs)
		cleanup = func() {
			_ = os.RemoveAll(home)
			// Remove fails on a folder that holds a session, and that run stays.
			if os.Remove(filepath.Join(logs, "sessions")) == nil {
				_ = os.RemoveAll(logs)
			}
		}
	}
	const provider = `[model_providers.roborev-route]
name = "roborev-route"
env_key = "CODEX_PHANTOM"
requires_openai_auth = false
wire_api = "responses"
`
	err = os.WriteFile(filepath.Join(home, "config.toml"), []byte(provider), 0o600)
	if err != nil {
		cleanup()
		return job, nil, err
	}
	job.Env = append(append([]string{}, job.Env...), "CODEX_HOME="+home)
	return job, cleanup, nil
}

// keepSessions creates the run's folder under LogDir and links home's sessions
// into it. Only sessions go there: Codex also fills a home with about 35
// folders of bundled skills and caches, and a session viewer that watches
// LogDir would spend a file watch on each of them for every job.
func (s *CodexSandbox) keepSessions(home string) (string, error) {
	label := filepath.Clean(s.Label)
	if !filepath.IsAbs(s.LogDir) || !filepath.IsLocal(s.Label) || strings.TrimSpace(s.Label) != s.Label || strings.TrimSpace(label) != label {
		return "", fmt.Errorf("sandbox log directory must be absolute and label must be trimmed and local")
	}
	for component := range strings.SplitSeq(label, string(filepath.Separator)) {
		if strings.HasPrefix(component, ".codex-run-v1-") {
			return "", fmt.Errorf("sandbox log label uses reserved prefix .codex-run-v1-")
		}
	}
	parent := filepath.Join(s.LogDir, s.Label)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create sandbox log directory: %w", err)
	}
	logs, err := os.MkdirTemp(parent, ".codex-run-v1-")
	if err != nil {
		return "", fmt.Errorf("create sandbox log directory: %w", err)
	}
	// This string-only struct cannot produce a json.Marshal error.
	metadata, _ := json.Marshal(struct {
		Label string `json:"label"`
	}{Label: filepath.ToSlash(label)})
	sessions := filepath.Join(logs, "sessions")
	err = os.WriteFile(filepath.Join(logs, "roborev.json"), metadata, 0o600)
	if err == nil {
		err = os.Mkdir(sessions, 0o700)
	}
	if err == nil {
		err = os.Symlink(sessions, filepath.Join(home, "sessions"))
	}
	if err != nil {
		_ = os.RemoveAll(logs)
		return "", fmt.Errorf("prepare sandbox session log: %w", err)
	}
	return logs, nil
}

// codexLoginRoute returns the API that accepts the host's Codex login and the
// Python subscript that reads its credential from auth.json. Codex uses an API
// key when auth_mode says so, or when auth_mode is absent and a key is stored.
// The upstream and subscript are fixed together before the run, so a login that
// changes kind during it never sends one kind of credential to the other API.
func codexLoginRoute(path string) (upstream, credential string, err error) {
	var login struct {
		Mode   string `json:"auth_mode"`
		APIKey string `json:"OPENAI_API_KEY"`
	}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &login)
	}
	if err != nil {
		return "", "", fmt.Errorf("read Codex login: %w", err)
	}
	if login.Mode == "apikey" || login.Mode == "" && login.APIKey != "" {
		return "https://api.openai.com/v1", `["OPENAI_API_KEY"]`, nil
	}
	return "https://chatgpt.com/backend-api/codex", `["tokens"]["access_token"]`, nil
}
