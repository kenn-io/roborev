package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type testReporter struct {
	steps    bytes.Buffer
	progress []int64
}

func (r *testReporter) Stepf(format string, args ...any) {
	_, _ = fmt.Fprintf(&r.steps, format, args...)
}

func (r *testReporter) Progress(downloaded, total int64) {
	r.progress = append(r.progress, downloaded, total)
}

func TestUpdaterPerformUpdateRefusesPackageManagedBuild(t *testing.T) {
	assert := assert.New(t)
	original := version.Distribution
	version.Distribution = "homebrew"
	t.Cleanup(func() { version.Distribution = original })

	currentBinary := filepath.Join(t.TempDir(), executableName(runtime.GOOS))
	require.NoError(t, os.WriteFile(currentBinary, []byte("package-managed-binary"), 0o755))
	requests := 0
	updater := NewUpdater(Deps{
		Executable: func() (string, error) { return currentBinary, nil },
		CacheDir:   t.TempDir,
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				return nil, fmt.Errorf("unexpected request to %s", req.URL)
			}),
		},
	})
	reporter := &testReporter{}
	err := updater.PerformUpdateContext(t.Context(), &UpdateInfo{
		AssetName:   "roborev.tar.gz",
		DownloadURL: "https://downloads.example/roborev.tar.gz",
		Checksum:    strings.Repeat("a", 64),
	}, reporter)
	require.EqualError(t, err, "self-update is disabled in this build: Homebrew manages this installation; use 'brew upgrade roborev' to update")
	assert.Equal(0, requests)
	installed, err := os.ReadFile(currentBinary)
	require.NoError(t, err)
	assert.Equal("package-managed-binary", string(installed))
	assert.Empty(reporter.steps.String())
}

func TestUpgradeHintNamesTheDeliveryChannel(t *testing.T) {
	original := version.Distribution
	t.Cleanup(func() { version.Distribution = original })

	tests := []struct {
		distribution string
		want         string
	}{
		{"", ""},
		{"kenn", ""},
		{"homebrew", "Homebrew manages this installation; use 'brew upgrade roborev' to update"},
		{"docker", "The container image manages this installation; pull a newer ghcr.io/kenn-io/roborev image to update"},
		{"nix", `Package "nix" manages this installation; upgrade roborev through that package manager`},
	}
	for _, tt := range tests {
		t.Run(tt.distribution, func(t *testing.T) {
			version.Distribution = tt.distribution
			assert.Equal(t, tt.want, UpgradeHint())
		})
	}
}

func TestUpdaterCheckForUpdateSkipsNetworkWithFreshCache(t *testing.T) {
	cacheDir := t.TempDir()
	now := time.Date(2026, 3, 19, 12, 0, 0, 0, time.UTC)
	writeCachedCheck(t, cacheDir, "v1.2.3", now.Add(-15*time.Minute))

	requests := 0
	updater := NewUpdater(Deps{
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				return nil, fmt.Errorf("unexpected request to %s", req.URL.String())
			}),
		},
		Now:      func() time.Time { return now },
		Version:  "v1.2.3",
		GOOS:     "darwin",
		GOARCH:   "arm64",
		CacheDir: func() string { return cacheDir },
	})

	info, err := updater.CheckForUpdate(false)
	require.NoError(t, err)
	require.Nil(t, info)
	assert.Equal(t, 0, requests)
}

func TestNewUpdaterDefaultClientDoesNotSetWholeRequestTimeout(t *testing.T) {
	updater := NewUpdater(Deps{})

	require.NotNil(t, updater.deps.Client)
	assert.Zero(t, updater.deps.Client.Timeout)
}

func TestUpdaterCheckForUpdateUsesKitConventionalReleaseDiscovery(t *testing.T) {
	const releaseTag = "v1.3.0"
	const assetName = "roborev_1.3.0_windows_amd64.zip"
	const checksum = "abc123def456789012345678901234567890123456789012345678901234abcd"

	apiBaseURL := "https://api.example.test"
	ghBaseURL := "https://github.example.test"
	latestPageURL := ghBaseURL + "/kenn-io/roborev/releases/latest"
	tagPageURL := ghBaseURL + "/kenn-io/roborev/releases/tag/" + releaseTag
	downloadBase := ghBaseURL + "/kenn-io/roborev/releases/download/" + releaseTag
	downloadURL := downloadBase + "/" + assetName
	checksumsURL := downloadBase + "/SHA256SUMS"
	seen := []string{}

	updater := NewUpdater(Deps{
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				seen = append(seen, req.Method+" "+req.URL.String())
				switch req.Method + " " + req.URL.String() {
				case "GET " + latestPageURL:
					require.Equal(t, http.MethodGet, req.Method)
					return newRedirectResponse(http.StatusFound, tagPageURL), nil
				case "GET " + tagPageURL:
					require.Equal(t, http.MethodGet, req.Method)
					resp := newHTTPResponse(http.StatusOK, "release page")
					resp.Request = req
					return resp, nil
				case "HEAD " + downloadURL:
					resp := newHTTPResponse(http.StatusOK, "")
					resp.ContentLength = 42
					return resp, nil
				case "HEAD " + downloadURL + ".sha256.sig",
					"HEAD " + downloadURL + ".sig":
					return newHTTPResponse(http.StatusNotFound, ""), nil
				case "GET " + checksumsURL:
					return newHTTPResponse(http.StatusOK, fmt.Sprintf("%s  %s\n", checksum, assetName)), nil
				default:
					return nil, fmt.Errorf("unexpected request to %s", req.URL.String())
				}
			}),
		},
		Now:              func() time.Time { return time.Unix(0, 0) },
		Version:          "v1.2.0",
		GOOS:             "windows",
		GOARCH:           "amd64",
		CacheDir:         t.TempDir,
		GitHubAPIBaseURL: apiBaseURL,
		GitHubBaseURL:    ghBaseURL,
	})

	info, err := updater.CheckForUpdate(true)
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, []string{
		http.MethodGet + " " + latestPageURL,
		http.MethodGet + " " + tagPageURL,
		http.MethodHead + " " + downloadURL,
		http.MethodHead + " " + downloadURL + ".sha256.sig",
		http.MethodHead + " " + downloadURL + ".sig",
		http.MethodGet + " " + checksumsURL,
	}, seen)
	assert.Equal(t, "kenn-io", info.Owner)
	assert.Equal(t, "roborev", info.Repo)
	assert.Equal(t, "windows", info.GOOS)
	assert.Equal(t, "amd64", info.GOARCH)
	assert.Equal(t, "v1.2.0", info.CurrentVersion)
	assert.Equal(t, releaseTag, info.LatestVersion)
	assert.Equal(t, assetName, info.AssetName)
	assert.Equal(t, downloadURL, info.DownloadURL)
	assert.Equal(t, int64(42), info.Size)
	assert.Equal(t, checksum, info.Checksum)
	assert.False(t, info.IsDevBuild)
}

// Official direct downloads ("kenn") update themselves, like builds with
// no Distribution.
func TestUpdaterPerformUpdateInstallsBinary(t *testing.T) {
	for _, distribution := range []string{"", "kenn"} {
		t.Run("distribution="+distribution, func(t *testing.T) {
			original := version.Distribution
			version.Distribution = distribution
			t.Cleanup(func() { version.Distribution = original })

			binaryName := "roborev"
			if runtime.GOOS == "windows" {
				binaryName = "roborev.exe"
			}

			newBinary := runnableBinary(t)
			archiveData := testutil.CreateTarGzip(t, []testutil.ArchiveEntry{
				{Name: binaryName, Content: string(newBinary), Mode: 0o755},
			})
			sum := sha256.Sum256(archiveData)
			expectedChecksum := hex.EncodeToString(sum[:])

			binDir := t.TempDir()
			currentBinary := filepath.Join(binDir, binaryName)
			require.NoError(t, os.WriteFile(currentBinary, []byte("old-binary"), 0o755))

			updater := NewUpdater(Deps{
				Client: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						require.Equal(t, "https://downloads.example/"+binaryName+".tar.gz", req.URL.String())
						return newBinaryResponse(http.StatusOK, archiveData), nil
					}),
				},
				Version:    "v1.2.0",
				GOOS:       runtime.GOOS,
				GOARCH:     runtime.GOARCH,
				Executable: func() (string, error) { return currentBinary, nil },
				CacheDir:   t.TempDir,
			})

			reporter := &testReporter{}
			err := updater.PerformUpdateContext(t.Context(), &UpdateInfo{
				AssetName:   binaryName + ".tar.gz",
				DownloadURL: "https://downloads.example/" + binaryName + ".tar.gz",
				Size:        int64(len(archiveData)),
				Checksum:    expectedChecksum,
			}, reporter)
			require.NoError(t, err)

			installed, readErr := os.ReadFile(currentBinary)
			require.NoError(t, readErr)
			assert.True(t, bytes.Equal(newBinary, installed), "new binary was not installed")
			requirePathMissing(t, currentBinary+".old")
			assert.Contains(t, reporter.steps.String(), "Downloading")
			assert.Contains(t, reporter.steps.String(), "Installing "+binaryName+"... OK")
			assert.NotEmpty(t, reporter.progress)
		})
	}
}

func TestUpdaterPerformUpdateInstallsWindowsZipBinary(t *testing.T) {
	const binaryName = "roborev.exe"
	const assetName = "roborev_1.3.0_windows_amd64.zip"

	newBinary := runnableBinary(t)
	archiveData := createTestZipArchiveBytes(t, []testutil.ArchiveEntry{
		{Name: binaryName, Content: string(newBinary), Mode: 0o755},
	})
	sum := sha256.Sum256(archiveData)
	expectedChecksum := hex.EncodeToString(sum[:])

	binDir := t.TempDir()
	currentBinary := filepath.Join(binDir, binaryName)
	require.NoError(t, os.WriteFile(currentBinary, []byte("old-windows-binary"), 0o755))

	updater := NewUpdater(Deps{
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "https://downloads.example/"+assetName, req.URL.String())
				return newBinaryResponse(http.StatusOK, archiveData), nil
			}),
		},
		Version:    "v1.2.0",
		GOOS:       "windows",
		GOARCH:     "amd64",
		Executable: func() (string, error) { return currentBinary, nil },
		CacheDir:   t.TempDir,
	})

	reporter := &testReporter{}
	err := updater.PerformUpdateContext(t.Context(), &UpdateInfo{
		AssetName:   assetName,
		DownloadURL: "https://downloads.example/" + assetName,
		Size:        int64(len(archiveData)),
		Checksum:    expectedChecksum,
	}, reporter)
	require.NoError(t, err)

	installed, readErr := os.ReadFile(currentBinary)
	require.NoError(t, readErr)
	assert.True(t, bytes.Equal(newBinary, installed), "new binary was not installed")
	requirePathMissing(t, currentBinary+".old")
	assert.Contains(t, reporter.steps.String(), "Downloading")
	assert.Contains(t, reporter.steps.String(), "Installing "+binaryName+"... OK")
	assert.NotEmpty(t, reporter.progress)
}

func TestUpdaterPerformUpdateKeepsBinaryWhenNewOneCannotStart(t *testing.T) {
	binaryName := executableName(runtime.GOOS)
	archiveData := testutil.CreateTarGzip(t, []testutil.ArchiveEntry{
		{Name: binaryName, Content: "not a program", Mode: 0o755},
	})
	sum := sha256.Sum256(archiveData)

	currentBinary := filepath.Join(t.TempDir(), binaryName)
	require.NoError(t, os.WriteFile(currentBinary, []byte("old-binary"), 0o755))

	updater := NewUpdater(Deps{
		Client: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return newBinaryResponse(http.StatusOK, archiveData), nil
			}),
		},
		Version:    "v1.2.0",
		Executable: func() (string, error) { return currentBinary, nil },
		CacheDir:   t.TempDir,
	})

	err := updater.PerformUpdateContext(t.Context(), &UpdateInfo{
		AssetName:   binaryName + ".tar.gz",
		DownloadURL: "https://downloads.example/" + binaryName + ".tar.gz",
		Size:        int64(len(archiveData)),
		Checksum:    hex.EncodeToString(sum[:]),
	}, &testReporter{})
	require.ErrorContains(t, err, "new binary failed to run; kept the installed binary")
	var startErr *os.PathError
	require.ErrorAs(t, err, &startErr)

	installed, readErr := os.ReadFile(currentBinary)
	require.NoError(t, readErr)
	assert.Equal(t, "old-binary", string(installed))
}

func TestUpdaterPerformUpdateContextCancelsBeforeInstall(t *testing.T) {
	binaryName := "roborev"
	if runtime.GOOS == "windows" {
		binaryName = "roborev.exe"
	}
	binDir := t.TempDir()
	currentBinary := filepath.Join(binDir, binaryName)
	require.NoError(t, os.WriteFile(currentBinary, []byte("old-binary"), 0o755))
	requestStarted := make(chan struct{})
	updater := NewUpdater(Deps{
		Client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				close(requestStarted)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}),
		},
		Version:    "v1.2.0",
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		Executable: func() (string, error) { return currentBinary, nil },
		CacheDir:   t.TempDir,
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- updater.PerformUpdateContext(ctx, &UpdateInfo{
			AssetName:   binaryName + ".tar.gz",
			DownloadURL: "https://downloads.example/" + binaryName + ".tar.gz",
			Checksum:    strings.Repeat("a", 64),
		}, &testReporter{})
	}()

	started := false
	select {
	case <-requestStarted:
		started = true
	case <-time.After(time.Second):
	}
	require.True(t, started, "download did not start")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	installed, err := os.ReadFile(currentBinary)
	require.NoError(t, err)
	assert.Equal(t, "old-binary", string(installed))
}

// runnableBinary returns this test binary, which exits 0 for --help. The
// updater runs a new binary before installing it.
func runnableBinary(t *testing.T) []byte {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(self)
	require.NoError(t, err)
	return data
}

func createTestZipArchiveBytes(t *testing.T, entries []testutil.ArchiveEntry) []byte {
	t.Helper()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	for _, entry := range entries {
		mode := entry.Mode
		if mode == 0 {
			mode = 0o644
		}
		header := &zip.FileHeader{Name: entry.Name}
		header.SetMode(os.FileMode(mode))
		writer, err := zw.CreateHeader(header)
		require.NoError(t, err)
		if len(entry.Content) > 0 {
			_, err := writer.Write([]byte(entry.Content))
			require.NoError(t, err)
		}
	}

	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func requirePathMissing(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	require.Error(t, err)
	require.True(t, os.IsNotExist(err), "expected %s to be absent, got %v", path, err)
}

func writeCachedCheck(t *testing.T, cacheDir, cachedVersion string, checkedAt time.Time) {
	t.Helper()
	data, err := json.Marshal(struct {
		CheckedAt time.Time `json:"checked_at"`
		Version   string    `json:"version"`
	}{
		CheckedAt: checkedAt,
		Version:   cachedVersion,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, cacheFileName), data, 0o600))
}

func newHTTPResponse(statusCode int, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func newRedirectResponse(statusCode int, location string) *http.Response {
	resp := newHTTPResponse(statusCode, "")
	resp.Header.Set("Location", location)
	return resp
}

func newBinaryResponse(statusCode int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     make(http.Header),
	}
}
