//go:build windows

package daemonapi

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
)

// ProcessIdentity represents the result of identifying a process.
type ProcessIdentity int

const (
	ProcessUnknown    ProcessIdentity = iota // Can't determine identity
	processIsRoborev                         // Confirmed roborev daemon
	processNotRoborev                        // Confirmed NOT roborev daemon
)

// IdentifyProcess checks if a process is a roborev daemon.
// Returns processIsRoborev, processNotRoborev, or ProcessUnknown.
// This prevents killing unrelated processes if a PID was reused.
var IdentifyProcess = identifyProcessImpl

func identifyProcessImpl(pid int) ProcessIdentity {
	// Callers check PID identity from daemon lifecycle and update paths that
	// do not carry a context; the probe ends on its own.
	ctx := context.Background()
	pidStr := strconv.Itoa(pid)

	// Try wmic first (available on most Windows versions)
	if cmdLine := getCommandLineWmic(ctx, pidStr); cmdLine != "" {
		return classifyCommandLine(cmdLine)
	}

	// Fall back to PowerShell Get-CimInstance (Win11 and newer without wmic)
	if cmdLine := getCommandLinePowerShell(ctx, pidStr); cmdLine != "" {
		return classifyCommandLine(cmdLine)
	}

	// Neither method worked - can't determine identity
	return ProcessUnknown
}

// getCommandLineWmic tries to get process command line via wmic.
// Returns empty string on failure or if no command line data.
func getCommandLineWmic(ctx context.Context, pidStr string) string {
	cmd := HiddenCommand(ctx, "wmic", "process", "where", "ProcessId="+pidStr, "get", "commandline")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	// wmic output has header line "CommandLine" followed by data
	return parseWmicOutput(string(output))
}

// getCommandLinePowerShell tries to get process command line via PowerShell.
// Returns empty string on failure or if no command line data.
func getCommandLinePowerShell(ctx context.Context, pidStr string) string {
	// Use Get-CimInstance which is the modern replacement for wmic
	// Force UTF-8 output to avoid UTF-16LE encoding issues when capturing stdout
	script := `[Console]::OutputEncoding=[Text.Encoding]::UTF8;` +
		`(Get-CimInstance Win32_Process -Filter "ProcessId=` + pidStr + `").CommandLine`
	cmd := HiddenCommand(ctx, "powershell", "-NoProfile", "-Command", script)
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return normalizeCommandLine(string(output))
}

// parseWmicOutput normalizes raw WMIC output and strips the "CommandLine" header.
// Returns the command line value, or empty string if only the header was present.
func parseWmicOutput(raw string) string {
	result := normalizeCommandLine(raw)
	lower := strings.ToLower(result)
	if strings.HasPrefix(lower, "commandline") {
		result = strings.TrimSpace(result[11:]) // len("commandline") == 11
	}
	return result
}

// normalizeCommandLine cleans up command line output from system tools.
// Strips BOMs, NUL bytes (from UTF-16LE encoding issues), and trims whitespace.
func normalizeCommandLine(s string) string {
	// Strip NUL bytes first (common with UTF-16LE encoding issues)
	s = strings.ReplaceAll(s, "\x00", "")
	// Strip UTF-8 BOM
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	// Strip UTF-16LE BOM (after NUL removal, this becomes \xff\xfe)
	s = strings.TrimPrefix(s, "\xff\xfe")
	// Strip UTF-16BE BOM
	s = strings.TrimPrefix(s, "\xfe\xff")
	return strings.TrimSpace(s)
}

// classifyCommandLine determines process identity from command line string.
func classifyCommandLine(cmdLine string) ProcessIdentity {
	// Strip any stray NUL bytes (can happen with encoding issues)
	cmdLine = strings.ReplaceAll(cmdLine, "\x00", "")
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" {
		// Empty command line - can't determine, treat as unknown
		return ProcessUnknown
	}
	if isRoborevDaemonCommand(cmdLine) {
		return processIsRoborev
	}
	// We got command line but it's not roborev daemon
	return processNotRoborev
}

// isRoborevDaemonCommand checks if a command line is a roborev daemon process.
// Requires "daemon" followed by "run" as the first subcommand to distinguish from
// CLI commands like "roborev daemon status" or "roborev daemon status --output run".
// Case-insensitive for Windows compatibility.
func isRoborevDaemonCommand(cmdLine string) bool {
	cmdLower := strings.ToLower(cmdLine)
	// Must contain roborev somewhere (binary name or path)
	if !strings.Contains(cmdLower, "roborev") {
		return false
	}
	// Tokenize and look for "daemon" followed by "run" as first subcommand
	fields := strings.Fields(cmdLower)
	foundDaemon := false
	for _, field := range fields {
		if !foundDaemon {
			// Look for "daemon" token (or path ending in \daemon or /daemon)
			if field == "daemon" || strings.HasSuffix(field, "\\daemon") || strings.HasSuffix(field, "/daemon") {
				foundDaemon = true
			}
			continue
		}
		// Skip flags
		if strings.HasPrefix(field, "-") {
			continue
		}
		// Skip tokens that look like flag values (paths, numbers, key=value)
		if looksLikeFlagValue(field) {
			continue
		}
		// First subcommand-like token after "daemon" - must be "run"
		return field == "run"
	}
	return false
}

// looksLikeFlagValue returns true if the token looks like a flag value rather
// than a subcommand. This helps distinguish "daemon --config C:\foo run" from
// "daemon status --output run".
func looksLikeFlagValue(token string) bool {
	// Paths contain separators
	if strings.ContainsAny(token, "/\\") {
		return true
	}
	// Windows drive letters or URLs contain colons
	if strings.Contains(token, ":") {
		return true
	}
	// Key=value pairs
	if strings.Contains(token, "=") {
		return true
	}
	// Numbers (port numbers, timeouts, etc.)
	if len(token) > 0 && token[0] >= '0' && token[0] <= '9' {
		return true
	}
	// File extensions suggest paths
	if strings.Contains(token, ".") {
		return true
	}
	return false
}

// isProcessAlive checks whether a process with the given PID exists.
func isProcessAlive(pid int) bool {
	return processExists(pid)
}

// processExists checks if a process with the given PID exists using the
// Win32 API directly. Spawning tasklist here would flash a console window on
// every liveness poll when the caller has no console of its own.
func processExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	const processQueryLimitedInformation = 0x1000
	const stillActive = 259 // STILL_ACTIVE
	handle, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		// Access denied means the process exists but belongs to another user.
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	defer func() { _ = syscall.CloseHandle(handle) }()
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		// Cannot tell - assume the process might exist to be safe.
		return true
	}
	return code == stillActive
}

// ProcessExists reports whether pid appears to name a live process.
func ProcessExists(pid int) bool {
	return processExists(pid)
}
