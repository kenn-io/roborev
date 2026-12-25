package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func installDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ROBOREV_INSTALL_DIR", dir)
	t.Setenv("ROBOREV_NO_MODIFY_PATH", "1")
	t.Setenv("ROBOREV_SKIP_CHECKSUM", "1")
	t.Setenv("ROBOREV_TEST_PROGRAM", newProgram(t, "package main\n\nfunc main() {}\n"))
	return dir
}

// newProgram builds the downloaded program: the installer runs it before installing it.
func newProgram(t *testing.T, code string) string {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	program := filepath.Join(dir, "roborev.exe")
	require.NoError(t, os.WriteFile(source, []byte(code), 0o600))
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", program, source).CombinedOutput()
	require.NoError(t, err, string(out))
	return program
}

func requireNewProgram(t *testing.T, installed string) {
	t.Helper()
	want, err := os.ReadFile(os.Getenv("ROBOREV_TEST_PROGRAM"))
	require.NoError(t, err)
	got, err := os.ReadFile(installed)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

const mockDownload = `
# Use this shell's Archive module even when CI launched Go from PowerShell 7.
$env:PSModulePath = Join-Path $PSHOME 'Modules'
function Invoke-WebRequest {
    param($Uri, $Method, $OutFile, [switch]$UseBasicParsing)
    if ($Method -eq 'Head') {
        return @{ BaseResponse = @{ ResponseUri = [uri]'https://example.org/releases/tag/v1.0.0' } }
    }
    if ($ProgressPreference -ne 'SilentlyContinue') { throw 'Download progress is enabled' }
    $source = Join-Path (Split-Path $OutFile) 'roborev.exe'
    [IO.File]::Copy($env:ROBOREV_TEST_PROGRAM, $source)
    Compress-Archive -LiteralPath $source -DestinationPath $OutFile
    Remove-Item -LiteralPath $source
}
`

func TestInstallWhileRunning(t *testing.T) {
	dir := installDir(t)
	backup := filepath.Join(dir, ".roborev-install-manual.exe.old")
	require.NoError(t, os.WriteFile(backup, []byte("keep"), 0o600))

	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", mockDownload+`
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'Continue'
$exe = Join-Path $env:ROBOREV_INSTALL_DIR 'roborev.exe'
Copy-Item "$env:SystemRoot\System32\ping.exe" $exe
$running = Start-Process $exe -ArgumentList '-t', '127.0.0.1' -NoNewWindow -PassThru
try {
    Get-Content -Raw ./install.ps1 | Invoke-Expression
    if ($running.HasExited) { throw 'Upgrade stopped the running executable' }
    if ($ProgressPreference -ne 'Continue') { throw 'Installer changed progress preference' }
} finally {
    if (!$running.HasExited) { $running.Kill() }
    $running.WaitForExit()
}
`)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	requireNewProgram(t, filepath.Join(dir, "roborev.exe"))
	require.FileExists(t, backup)
}

func TestInstallRestoresPreviousBinary(t *testing.T) {
	dir := installDir(t)
	exe := filepath.Join(dir, "roborev.exe")
	require.NoError(t, os.WriteFile(exe, []byte("old binary"), 0o600))

	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", mockDownload+`
$ErrorActionPreference = 'Stop'
# Block the final rename: a handle that doesn't share delete still lets the file run.
function Copy-Item {
    param($LiteralPath, $Destination)
    [IO.File]::Copy($LiteralPath, $Destination)
    $script:stagedHandle = [IO.File]::Open($Destination, 'Open', 'Read', 'Read')
    $script:stagedPath = $Destination
}
try {
    Get-Content -Raw ./install.ps1 | Invoke-Expression
    throw 'Expected the final rename to fail'
} catch {
    if (!$script:stagedPath -or $_.Exception.Message -notlike "Could not replace *") { throw }
    if (!$_.Exception.Message.Contains($script:stagedPath)) { throw }
}
exit 0
`)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	got, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.Equal(t, "old binary", string(got))
}

func TestInstallRefusesProgramThatCannotRun(t *testing.T) {
	dir := installDir(t)
	t.Setenv("ROBOREV_TEST_PROGRAM", newProgram(t, "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(1) }\n"))
	exe := filepath.Join(dir, "roborev.exe")
	require.NoError(t, os.WriteFile(exe, []byte("old binary"), 0o600))

	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", mockDownload+`
$ErrorActionPreference = 'Stop'
try {
    Get-Content -Raw ./install.ps1 | Invoke-Expression
    throw 'Expected the installer to refuse the program'
} catch {
    if ($_.Exception.Message -notlike "*cannot run on this computer*Exit code 1*") { throw }
}
exit 0
`)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	got, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.Equal(t, "old binary", string(got))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "staged download left behind")
}
