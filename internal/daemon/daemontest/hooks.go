package daemontest

import (
	"path/filepath"
	"runtime"
)

// TouchCmd returns a platform-appropriate shell command to create a file.
// Uses forward slashes on Windows to avoid TOML/shell escaping issues.
func TouchCmd(path string) string {
	if runtime.GOOS == "windows" {
		// runHook uses PowerShell on Windows, so use PowerShell commands directly.
		// Use forward slashes — PowerShell resolves them correctly.
		return "New-Item -ItemType File -Force -Path '" + filepath.ToSlash(path) + "'"
	}
	return "touch " + path
}
