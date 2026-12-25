// Package editor collects text from the user's editor.
package editor

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Edit opens an empty temp file, named after pattern, in $VISUAL, $EDITOR or
// vim and returns what the user saved, with surrounding space trimmed.
func Edit(ctx context.Context, pattern string) (string, error) {
	editor := cmp.Or(strings.TrimSpace(os.Getenv("VISUAL")), strings.TrimSpace(os.Getenv("EDITOR")), "vim")

	tmpfile, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	tmpfile.Close()
	defer os.Remove(tmpfile.Name())

	var cmd *exec.Cmd
	// Preserve unquoted executable paths containing spaces.
	if resolved, lookupErr := exec.LookPath(editor); lookupErr == nil {
		cmd = exec.CommandContext(ctx, resolved, tmpfile.Name())
	} else {
		cmd = shellCommand(ctx, editor, tmpfile.Name())
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("editor failed: %w", err)
	}

	content, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		return "", fmt.Errorf("read comment: %w", err)
	}
	return strings.TrimSpace(string(content)), nil
}
