package procutil

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// UserToolDirs lists the directories where common installers, version
// managers, and package managers put a user's commands. A daemon inherits the
// PATH of whatever started it: a service manager, a supervisor, or a hook.
// That PATH often lacks these directories, so agents installed through them
// would not be found. On Windows it lists the folders the Claude Code and
// Codex installers and npm put commands in, and Node.js, which npm's commands
// need.
func UserToolDirs(home string, getenv func(string) string) []string {
	if runtime.GOOS == "windows" {
		return windowsToolDirs(home, getenv)
	}
	if home == "" {
		return nil
	}
	dataHome := getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	miseData := getenv("MISE_DATA_DIR")
	if miseData == "" {
		miseData = filepath.Join(dataHome, "mise")
	}
	asdfData := getenv("ASDF_DATA_DIR")
	if asdfData == "" {
		asdfData = filepath.Join(home, ".asdf")
	}
	dirs := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(miseData, "shims"),
		filepath.Join(asdfData, "shims"),
		filepath.Join(home, ".nix-profile", "bin"),
	}
	if user := getenv("USER"); user != "" {
		dirs = append(dirs, filepath.Join("/etc/profiles/per-user", user, "bin"))
	}
	return append(dirs,
		"/nix/var/nix/profiles/default/bin",
		"/run/current-system/sw/bin",
		"/opt/homebrew/bin",
		"/home/linuxbrew/.linuxbrew/bin",
		"/usr/local/bin",
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".bun", "bin"),
		filepath.Join(home, ".volta", "bin"),
		filepath.Join(home, ".cargo", "bin"),
	)
}

func windowsToolDirs(home string, getenv func(string) string) []string {
	dirs := []string{filepath.Join(home, ".local", "bin")}
	if base := getenv("LOCALAPPDATA"); base != "" {
		dirs = append(dirs, filepath.Join(base, "Programs", "OpenAI", "Codex", "bin"))
	}
	if base := getenv("APPDATA"); base != "" {
		dirs = append(dirs, filepath.Join(base, "npm"))
	}
	if base := getenv("ProgramFiles"); base != "" {
		dirs = append(dirs, filepath.Join(base, "nodejs"))
	}
	return dirs
}

// AppendPathDirs appends each directory in dirs that is not already in
// pathList, whether or not it exists yet, so a command installed there later
// is found. Existing entries keep their order and precedence. It returns the
// new list and the directories it added.
func AppendPathDirs(pathList string, dirs []string) (string, []string) {
	entries := filepath.SplitList(pathList)
	var added []string
	for _, dir := range dirs {
		if slices.Contains(entries, dir) {
			continue
		}
		entries = append(entries, dir)
		added = append(added, dir)
	}
	return joinPathList(entries), added
}

// joinPathList is filepath.SplitList's inverse: on Windows an entry holding a
// separator is quoted so it stays one entry.
func joinPathList(entries []string) string {
	sep := string(os.PathListSeparator)
	quoted := make([]string, len(entries))
	for i, entry := range entries {
		quoted[i] = entry
		if os.PathSeparator == '\\' && strings.Contains(entry, sep) {
			quoted[i] = `"` + entry + `"`
		}
	}
	return strings.Join(quoted, sep)
}
