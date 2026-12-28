// Package cicheck prepares and reads the sandboxed check that verifies CI findings, and finds the
// repositories to poll.
package cicheck

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/pathenv"

	"go.kenn.io/roborev/internal/daemonapi"
)

// ResolveCICheckCodex returns the Codex command and the path the sandbox must read to run it.
// A standalone binary is granted alone, because its directory, such as ~/.local/bin, can hold
// other files. The npm package's directory holds only Codex and its helper programs.
func ResolveCICheckCodex(ctx context.Context, dir, command string) (string, string, error) {
	codex, err := ResolveCICheckCommand(ctx, dir, command)
	if err != nil {
		return "", "", fmt.Errorf("find checker codex: %w", err)
	}
	real, err := filepath.EvalSymlinks(codex)
	if err != nil {
		return "", "", err
	}
	// mise's npm backend uses a shell shim beside the linked @openai package.
	if filepath.Base(real) == "codex" && filepath.Base(filepath.Dir(real)) == ".bin" {
		real, err = filepath.EvalSymlinks(filepath.Join(filepath.Dir(real), "..", "@openai", "codex", "bin", "codex.js"))
		if err != nil {
			return "", "", err
		}
	}
	// The npm launcher needs Node, so run the native package installed beside @openai/codex.
	if filepath.Base(real) == "codex.js" && filepath.Base(filepath.Dir(real)) == "bin" && filepath.Base(filepath.Dir(filepath.Dir(real))) == "codex" {
		scope := filepath.Dir(filepath.Dir(filepath.Dir(real)))
		real, err = filepath.EvalSymlinks(filepath.Join(scope, "codex-linux-x64", "vendor", "x86_64-unknown-linux-musl", "bin", "codex"))
		if err != nil {
			return "", "", fmt.Errorf("find checker Codex native package: %w", err)
		}
		return real, filepath.Dir(real), nil
	}
	return codex, real, nil
}

func ResolveCICheckCommand(ctx context.Context, dir, name string) (string, error) {
	command, err := pathenv.LookPath(name)
	if err != nil {
		return "", err
	}
	command, err = filepath.Abs(command)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(command)
	if err != nil {
		return "", err
	}
	// Resolve mise outside the checkout so repository config cannot select a tool.
	if filepath.Base(real) == "mise" {
		which := daemonapi.HiddenCommand(ctx, real, "which", filepath.Base(name))
		which.Dir = dir
		path, err := which.Output()
		if err != nil {
			return "", err
		}
		return filepath.Abs(strings.TrimSpace(string(path)))
	}
	return command, nil
}
