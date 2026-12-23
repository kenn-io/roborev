package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallWhileRunning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_INSTALL_DIR", dir)
	t.Setenv("ROBOREV_NO_MODIFY_PATH", "1")
	t.Setenv("ROBOREV_SKIP_CHECKSUM", "1")
	backup := filepath.Join(dir, ".roborev-install-manual.exe.old")
	require.NoError(t, os.WriteFile(backup, []byte("keep"), 0600))

	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'Continue'
$exe = Join-Path $env:ROBOREV_INSTALL_DIR 'roborev.exe'
Copy-Item "$env:SystemRoot\System32\ping.exe" $exe
function Invoke-WebRequest {
    param($Uri, $Method, $OutFile, [switch]$UseBasicParsing)
    if ($Method -eq 'Head') {
        return @{ BaseResponse = @{ ResponseUri = [uri]'https://example.org/releases/tag/v1.0.0' } }
    }
    $source = Join-Path (Split-Path $OutFile) 'roborev.exe'
    [IO.File]::WriteAllText($source, 'new binary')
    Compress-Archive -LiteralPath $source -DestinationPath $OutFile
    Remove-Item -LiteralPath $source
}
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
	got, err := os.ReadFile(filepath.Join(dir, "roborev.exe"))
	require.NoError(t, err)
	require.Equal(t, "new binary", string(got))
	require.FileExists(t, backup)
}
