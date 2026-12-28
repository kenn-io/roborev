package prompt

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/kit/textdecode"
)

// ReadRunTask appends piped input to the task supplied on the command line.
func ReadRunTask(ctx context.Context, args []string, stdin *os.File) (string, error) {
	task := strings.Join(args, " ")
	stat, err := stdin.Stat()
	if err != nil {
		if len(args) > 0 {
			return task, nil
		}
		return "", fmt.Errorf("unable to read stdin: %w", err)
	}
	if (stat.Mode() & os.ModeCharDevice) != 0 {
		if len(args) > 0 {
			return task, nil
		}
		return "", fmt.Errorf("no prompt provided - pass as argument or pipe via stdin")
	}
	data, err := readText(ctx, stdin)
	if err != nil {
		return "", fmt.Errorf("reading stdin: %w", err)
	}
	if len(data) == 0 {
		return task, nil
	}
	if task != "" {
		return task + "\n\n" + data, nil
	}
	return data, nil
}

// readText reads text a person saved, including Windows PowerShell's UTF-8 and
// UTF-16 marks and Windows-1252, as UTF-8 without the mark.
func readText(ctx context.Context, src io.Reader) (string, error) {
	r, _, err := textdecode.NewReader(ctx, src, "", false)
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(r)
	return string(data), err
}
