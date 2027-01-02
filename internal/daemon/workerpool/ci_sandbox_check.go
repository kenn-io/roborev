package workerpool

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"

	"go.kenn.io/roborev/internal/agent"
)

const ciSandboxCheckPrompt = `Run a shell command that prints the file sandbox-check.txt in this repository. Return exactly what it prints as contents.`

var ciSandboxCheckSchema = jsontext.Value(`{"type":"object","additionalProperties":false,"required":["contents"],"properties":{"contents":{"type":"string"}}}`)

// CheckCIReviewSandbox runs a in the sandbox that ci.sandbox_reviews gives
// reviewers and returns what a read there. It fails unless a runs a command in
// a scratch repository and returns the random text committed to it. logDir is
// ci.check_log_dir; the check removes the session it writes there.
func CheckCIReviewSandbox(ctx context.Context, a agent.Agent, logDir string) (string, error) {
	return checkCIReviewSandbox(ctx, a, &agent.CodexSandbox{LogDir: logDir})
}

func checkCIReviewSandbox(ctx context.Context, a agent.Agent, confined *agent.CodexSandbox) (_ string, err error) {
	codex, ok := a.(*agent.CodexAgent)
	if !ok {
		return "", fmt.Errorf("%w, not %s", errCIReviewSandboxAgent, a.Name())
	}
	checkout, err := os.MkdirTemp("", "roborev-sandbox-check-*")
	if err != nil {
		return "", fmt.Errorf("create sandbox check repository: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(checkout)) }()
	want := rand.Text()
	if err := os.WriteFile(filepath.Join(checkout, "sandbox-check.txt"), []byte(want+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("create sandbox check repository: %w", err)
	}
	git := gitcmd.New().WithConfig("core.hooksPath", os.DevNull).WithConfig("commit.gpgSign", "false").
		WithConfig("user.name", "roborev").WithConfig("user.email", "roborev@localhost")
	for _, args := range [][]string{{"init", "--quiet"}, {"add", "sandbox-check.txt"}, {"commit", "--quiet", "-m", "Sandbox check"}} {
		if output, err := git.Command(ctx, checkout, args...).CombinedOutput(); err != nil {
			return "", fmt.Errorf("create sandbox check repository: %w: %s", err, output)
		}
	}
	if confined.LogDir != "" {
		// Reviews fail when this directory is not writable, so the check uses it too.
		confined.Label = filepath.Base(checkout)
		defer func() { err = errors.Join(err, os.RemoveAll(filepath.Join(confined.LogDir, confined.Label))) }()
	}
	s, err := newCIReviewSandbox(ctx, checkout)
	if err != nil {
		return "", err
	}
	sandboxed, err := confineCIReviewCodex(ctx, codex, confined, s)
	if err != nil {
		return "", fmt.Errorf("prepare review sandbox: %w", err)
	}
	raw, err := sandboxed.ReviewWithSchema(ctx, s.repo, "HEAD", ciSandboxCheckPrompt, ciSandboxCheckSchema, nil)
	if err != nil {
		return "", err
	}
	var answer struct {
		Contents string `json:"contents"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("decode sandbox check answer: %w", err)
	}
	if got := strings.TrimSpace(answer.Contents); got != want {
		return "", fmt.Errorf("sandboxed Codex answered %q instead of the file's contents", got)
	}
	return want, nil
}
