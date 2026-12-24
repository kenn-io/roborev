package postcommit

import (
	"path/filepath"

	"go.kenn.io/roborev/internal/config"
)

// LogPath returns the JSONL file hookLog appends to.
func LogPath() string {
	if LogPathOverride != "" {
		return LogPathOverride
	}
	return filepath.Join(config.DataDir(), "post-commit.log")
}

// LogPathOverride can be overridden in tests.
var LogPathOverride = ""
