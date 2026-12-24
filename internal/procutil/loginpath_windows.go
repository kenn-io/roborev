package procutil

import (
	"context"
	"os"

	"go.kenn.io/kit/pathenv"
)

// LoginShellPATH reads the current user PATH, including changes made since the daemon started.
func LoginShellPATH(context.Context) (string, error) {
	if err := pathenv.RefreshPath(); err != nil {
		return "", err
	}
	return os.Getenv("PATH"), nil
}
