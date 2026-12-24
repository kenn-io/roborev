package update

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"go.kenn.io/kit/pathresolve"
	"go.kenn.io/kit/selfupdate"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/version"
)

const (
	releaseOwner         = "kenn-io"
	releaseRepo          = "roborev"
	binaryName           = "roborev"
	cacheFileName        = "update_check.json"
	cacheDuration        = time.Hour
	defaultGitHubBaseURL = "https://github.com"
	metadataTimeout      = 30 * time.Second
	downloadTimeout      = 30 * time.Minute
)

type UpdateInfo = selfupdate.Info

type Reporter interface {
	Stepf(format string, args ...any)
	Progress(downloaded, total int64)
}

type Deps struct {
	Client           *http.Client
	Now              func() time.Time
	Version          string
	GOOS             string
	GOARCH           string
	CacheDir         func() string
	Executable       func() (string, error)
	GitHubAPIBaseURL string
	GitHubBaseURL    string
}

type Updater struct {
	deps Deps
}

type nopReporter struct{}

// directDistribution marks official direct downloads. They update
// themselves, like builds with no Distribution.
const directDistribution = "kenn"

// PackageManaged reports whether a package manager owns updates for this
// build. Such builds may check for releases but never replace themselves.
func PackageManaged() bool {
	return version.Distribution != "" && version.Distribution != directDistribution
}

// UpgradeHint tells users of a package-managed build how to upgrade. It is
// empty for builds that update themselves.
func UpgradeHint() string {
	if !PackageManaged() {
		return ""
	}
	switch version.Distribution {
	case "homebrew":
		return "Homebrew manages this installation; use 'brew upgrade roborev' to update"
	case "docker":
		return "The container image manages this installation; pull a newer ghcr.io/kenn-io/roborev image to update"
	default:
		return fmt.Sprintf("Package %q manages this installation; upgrade roborev through that package manager", version.Distribution)
	}
}

// ManagedUpdateError returns the error for a refused self-update, or nil
// when this build may update itself.
func ManagedUpdateError() error {
	if !PackageManaged() {
		return nil
	}
	return errors.New("self-update is disabled in this build: " + UpgradeHint())
}

func CheckForUpdate(forceCheck bool) (*UpdateInfo, error) {
	return defaultUpdater().CheckForUpdate(forceCheck)
}

func PerformUpdateWithReporter(
	ctx context.Context, info *UpdateInfo, reporter Reporter,
) error {
	return defaultUpdater().PerformUpdateContext(ctx, info, reporter)
}

func NewUpdater(deps Deps) *Updater {
	if deps.Client == nil {
		deps.Client = defaultHTTPClient()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Version == "" {
		deps.Version = version.Version
	}
	if deps.GOOS == "" {
		deps.GOOS = runtime.GOOS
	}
	if deps.GOARCH == "" {
		deps.GOARCH = runtime.GOARCH
	}
	if deps.CacheDir == nil {
		deps.CacheDir = config.DataDir
	}
	if deps.Executable == nil {
		deps.Executable = os.Executable
	}
	if deps.GitHubBaseURL == "" {
		deps.GitHubBaseURL = defaultGitHubBaseURL
	}
	return &Updater{deps: deps}
}

func defaultUpdater() *Updater {
	return NewUpdater(Deps{})
}

func (u *Updater) CheckForUpdate(forceCheck bool) (*UpdateInfo, error) {
	if selfupdate.IsDevBuildVersion(u.deps.Version) && !forceCheck {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	return u.client().Check(ctx, selfupdate.CheckOptions{
		Force:  forceCheck,
		GOOS:   u.deps.GOOS,
		GOARCH: u.deps.GOARCH,
	})
}

func (u *Updater) PerformUpdateContext(
	ctx context.Context, info *UpdateInfo, reporter Reporter,
) error {
	if err := ManagedUpdateError(); err != nil {
		return err
	}
	reporter = normalizeReporter(reporter)
	if info == nil {
		return fmt.Errorf("update info is nil")
	}
	if info.Checksum == "" {
		return fmt.Errorf("no checksum available for %s - refusing to install unverified binary", info.AssetName)
	}

	installDir, err := u.installDir()
	if err != nil {
		return err
	}
	targetBinary := executableName(u.deps.GOOS)
	dstPath := filepath.Join(installDir, targetBinary)

	reporter.Stepf("Downloading %s...\n", info.AssetName)
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	if err := u.client().Install(ctx, info, selfupdate.InstallOptions{
		DestinationPath:   dstPath,
		ArchiveBinaryName: targetBinary,
		Progress:          reporter.Progress,
	}); err != nil {
		return err
	}
	reporter.Stepf("Installing %s... OK\n", targetBinary)
	return nil
}

func (u *Updater) client() selfupdate.Client {
	return selfupdate.Client{
		Owner:                  releaseOwner,
		Repo:                   releaseRepo,
		BinaryName:             binaryName,
		CurrentVersion:         u.deps.Version,
		CacheDir:               u.deps.CacheDir(),
		HTTPClient:             u.deps.Client,
		Clock:                  u.deps.Now,
		GitHubAPIBaseURL:       u.deps.GitHubAPIBaseURL,
		GitHubWebBaseURL:       u.deps.GitHubBaseURL,
		GitHubToken:            selfupdate.EnvironmentGitHubToken(),
		UserAgent:              "roborev/" + u.deps.Version,
		CacheFileName:          cacheFileName,
		CacheDuration:          cacheDuration,
		AllowUnsignedChecksums: true,
	}
}

func (u *Updater) installDir() (string, error) {
	currentExe, err := u.deps.Executable()
	if err != nil {
		return "", fmt.Errorf("find current executable: %w", err)
	}
	currentExe, err = pathresolve.EvalSymlinks(currentExe)
	if err != nil {
		return "", fmt.Errorf("resolve symlinks: %w", err)
	}
	return filepath.Dir(currentExe), nil
}

func executableName(goos string) string {
	if goos == "windows" {
		return binaryName + ".exe"
	}
	return binaryName
}

func FormatSize(bytes int64) string {
	return selfupdate.FormatSize(bytes)
}

func normalizeReporter(reporter Reporter) Reporter {
	if reporter == nil {
		return nopReporter{}
	}
	return reporter
}

func defaultHTTPClient() *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{}
	}
	cloned := transport.Clone()
	cloned.ResponseHeaderTimeout = metadataTimeout
	return &http.Client{Transport: cloned}
}

func (nopReporter) Stepf(string, ...any) {}

func (nopReporter) Progress(int64, int64) {}
