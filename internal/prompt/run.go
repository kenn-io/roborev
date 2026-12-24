package prompt

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// ReadRunTask appends piped input to the task supplied on the command line.
func ReadRunTask(args []string, stdin *os.File) (string, error) {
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
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("reading stdin: %w", err)
	}
	if len(data) == 0 {
		return task, nil
	}
	if task != "" {
		return task + "\n\n" + string(data), nil
	}
	return string(data), nil
}
