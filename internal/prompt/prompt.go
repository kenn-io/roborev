package prompt

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

// xmlEscaper escapes the characters that could close a wrapper tag or an
// attribute. Unlike xml.EscapeText it keeps newlines and tabs, so a
// multi-line commit message or diff still reads as lines.
var xmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&#34;",
	"'", "&#39;",
)

// escapeXML escapes XML special characters so untrusted commit metadata
// (subject, author, body) cannot break out of the <commit-message> /
// <commit-messages> wrapper tags and inject synthetic structure into the
// prompt.
func escapeXML(s string) string {
	return xmlEscaper.Replace(s)
}

// MaxPromptSize is the legacy maximum size of a prompt in bytes (250KB).
// New code should use Builder.maxPromptSize() which respects config.
const MaxPromptSize = 250 * 1024

// noSkillsInstruction tells agents not to delegate the review to external
// tools or skills, and to return only the final review content. Verdict
// parsing intentionally does not try to decode narrative process updates or
// caveats in free-form prose; those output-shaping issues are better handled
// in the prompt than in deterministic parsing heuristics.
const noSkillsInstruction = `

IMPORTANT: Perform this review yourself. Do NOT use any external skills, slash commands, or CLI tools (such as "roborev review") to delegate it.

Return only the final review content. Do NOT include process narration or front matter such as "Reviewing the diff...". Finish all tool use first and put the final review only after the last tool call.`

// toolchainVerificationInstruction tells reviewers to base version- and
// availability-related findings on the repo's actual toolchain and dependency
// manifests rather than stale model memory. Models err both ways: flagging
// valid recent additions (e.g. Go's sync.WaitGroup.Go) as "nonexistent", and
// missing real calls to APIs that do not exist for the configured versions.
// Checking the manifests keeps the call accurate in both directions.
const toolchainVerificationInstruction = `

IMPORTANT: Judge whether a feature or API exists from the project's toolchain and dependency manifests (go.mod, package.json plus lockfile, pyproject.toml, Cargo.toml, and equivalents), not your own memory, which may be stale. This cuts both ways: do not flag valid recent features as broken, and do not miss calls to APIs that genuinely do not exist for the pinned versions. Check every language the change touches.`

// antiTestSlopInstruction keeps reviewers from recommending tests that cannot
// detect a behavioral regression because their assertions restate the code.
const antiTestSlopInstruction = `

IMPORTANT: Do not report a missing test when the only proposed test would be tautological — one that matches source text against a regex, checks that code is present, or restates a constant's value. Recommended tests must exercise observable behavior, invariants, failure modes, or integration boundaries.`

// HistoricalReviewContext holds a commit SHA and its associated review (if any) plus responses.
type HistoricalReviewContext struct {
	SHA       string
	Review    *storage.Review
	Responses []storage.Response
}

// Builder constructs review prompts
type Builder struct {
	db             *storage.DB
	globalCfg      *config.Config // optional global config for exclude patterns
	repoCfg        *config.RepoConfig
	repoCfgSet     bool
	repoCfgRef     string
	ctx            context.Context //nolint:containedctx // WithContext scopes one build, as http.Request.WithContext does
	repoPath       string
	configRepoPath string
	planSkillRoot  string
	repoID         int64
	kataClient     kata.Client
	kataReplies    *KataContextCache
	sessionContext bool
	// structuredOutput appends the JSON output instruction to built-in
	// review prompts when the agent will return schema-constrained findings.
	structuredOutput bool
	pullRequest      PullRequest
	// binaryEvidence hands reviewers committed copies of changed binary files.
	binaryEvidence bool
}

// PullRequest is the title and description of the pull request whose
// commits a range review covers.
type PullRequest struct {
	Title       string
	Description string
}

// DiffFilePathPlaceholder is a sentinel path embedded in prebuilt
// prompts for oversized diffs. The worker replaces it with a real
// diff file path at execution time so the stored prompt remains
// reusable across retries.
const DiffFilePathPlaceholder = "/tmp/roborev diff placeholder"

const DefaultStaleSnapshotAge = 24 * time.Hour

const snapshotMarkerFile = ".roborev-snapshot"

var (
	activeSnapshotDirs sync.Map
	// Protects the lifecycle window where snapshot directories are created,
	// marked, and registered before cleanup may consider them stale.
	snapshotLifecycleMu sync.Mutex
)

// NewBuilder creates a new prompt builder
func NewBuilder(db *storage.DB) *Builder {
	return &Builder{db: db}
}

// NewBuilderWithConfig creates a prompt builder that also resolves
// global config settings (e.g., exclude_patterns).
func NewBuilderWithConfig(
	db *storage.DB, globalCfg *config.Config,
) *Builder {
	return &Builder{db: db, globalCfg: globalCfg}
}

// WithContext returns a builder that uses ctx for git operations.
func (b *Builder) WithContext(ctx context.Context) *Builder {
	next := *b
	next.ctx = ctx
	return &next
}

// ForRepo returns a builder scoped to a repository.
func (b *Builder) ForRepo(repoPath string, repoID int64) *Builder {
	next := *b
	next.repoPath = repoPath
	next.configRepoPath = repoPath
	next.repoID = repoID
	return &next
}

// WithConfigRepoPath resolves repo-local review policy and configuration
// from configRepoPath while keeping Git reads scoped to the ForRepo checkout.
func (b *Builder) WithConfigRepoPath(configRepoPath string) *Builder {
	next := *b
	next.configRepoPath = configRepoPath
	return &next
}

func (b *Builder) resolvedConfigRepoPath() string {
	if b.configRepoPath != "" {
		return b.configRepoPath
	}
	return b.repoPath
}

// WithStructuredOutput returns a builder that tells built-in review prompts
// the response will be constrained by Roborev's review JSON Schema. Custom
// review types always carry that instruction.
func (b *Builder) WithStructuredOutput(enabled bool) *Builder {
	next := *b
	next.structuredOutput = enabled
	return &next
}

// WithPullRequest returns a builder whose range reviews show the pull
// request's title and description as the author's statement of intent.
func (b *Builder) WithPullRequest(pr PullRequest) *Builder {
	next := *b
	next.pullRequest = pr
	return &next
}

// WithKataClient returns a builder that resolves kata task context via client.
// A nil client disables kata context.
func (b *Builder) WithKataClient(client kata.Client) *Builder {
	next := *b
	next.kataClient = client
	return &next
}

// WithKataReplies shares one invocation cache through builder copies.
func (b *Builder) WithKataReplies(cache *KataContextCache) *Builder {
	next := *b
	next.kataReplies = cache
	return &next
}

// WithPlanSkillRoot sets the local skill directory used when assembling a
// plan prompt from another checkout, such as a detached target-branch worktree.
func (b *Builder) WithPlanSkillRoot(repoPath string) *Builder {
	next := *b
	next.planSkillRoot = repoPath
	return &next
}

// WithRepoConfig supplies an already-loaded repository config. When ref is
// non-empty, repo-defined custom template files are read from that Git ref
// instead of the working tree. CI uses this to keep prompt configuration on
// the trusted base branch.
func (b *Builder) WithRepoConfig(
	repoCfg *config.RepoConfig,
	ref string,
) *Builder {
	next := *b
	next.repoCfg = repoCfg
	next.repoCfgSet = true
	next.repoCfgRef = strings.TrimSpace(ref)
	return &next
}

// resolveMaxPromptSize returns the effective prompt budget from config.
func (b *Builder) resolveMaxPromptSize() int {
	return config.ResolveMaxPromptSize(b.resolvedConfigRepoPath(), b.globalCfg)
}

// resolveExcludes returns the merged exclude patterns for a repo.
// Security reviews skip repo-level patterns to prevent a compromised
// default branch from hiding files from review.
func (b *Builder) resolveExcludes(
	reviewType string,
) []string {
	return config.ResolveExcludePatterns(
		b.context(), b.resolvedConfigRepoPath(), b.globalCfg, reviewType,
	)
}

func (b *Builder) context() context.Context {
	if b.ctx != nil {
		return b.ctx
	}
	return context.Background()
}

// Build constructs a review prompt for a commit or range with context from previous reviews.
// reviewType selects the system prompt variant (e.g., "security"); any default alias (see config.IsDefaultReviewType) uses the standard prompt, and "exhaustive" adds a size-scaled instruction to it.
func (b *Builder) Build(gitRef string, contextCount int, agentName, reviewType, minSeverity string) (string, error) {
	return b.BuildWithAdditionalContext(gitRef, contextCount, agentName, reviewType, minSeverity, "")
}

// BuildWithAdditionalContext constructs a review prompt with an optional
// caller-provided markdown context block inserted ahead of the current diff.
func (b *Builder) BuildWithAdditionalContext(gitRef string, contextCount int, agentName, reviewType, minSeverity, additionalContext string) (string, error) {
	result, err := b.BuildResultWithAdditionalContext(gitRef, contextCount, agentName, reviewType, minSeverity, additionalContext)
	return result.Prompt, err
}

func (b *Builder) buildWithOpts(gitRef string, contextCount int, agentName, reviewType string, opts buildOpts) (string, error) {
	if git.IsRange(gitRef) {
		return b.buildRangePrompt(gitRef, contextCount, agentName, reviewType, opts)
	}
	return b.buildSinglePrompt(gitRef, contextCount, agentName, reviewType, opts)
}

// BuildResult holds the full prompt and the exact rendered custom rubric.
type BuildResult struct {
	Prompt       string
	Rubric       []byte
	RubricSHA256 string
	// RubricArchiveEnabled is captured with the exact rendered bytes.
	RubricArchiveEnabled    bool
	RubricArchiveSkipReason string
}

func (r *BuildResult) setRubric(rubric []byte) {
	r.Rubric = rubric
	r.RubricSHA256 = fmt.Sprintf("%x", sha256.Sum256(r.Rubric))
}

// BuildResultWithAdditionalContext retains the rubric rendered for a prebuilt prompt.
func (b *Builder) BuildResultWithAdditionalContext(gitRef string, contextCount int, agentName, reviewType, minSeverity, additionalContext string) (BuildResult, error) {
	var result BuildResult
	var err error
	result.Prompt, err = b.buildWithOpts(gitRef, contextCount, agentName, reviewType, buildOpts{additionalContext: additionalContext, minSeverity: minSeverity, result: &result})
	return result, err
}

// SnapshotResult holds a prompt and cleanup for its temporary reference files.
type SnapshotResult struct {
	Prompt   string
	FilePath string
	Cleanup  func()
}

// SnapshotTarget controls where prompt, diff, and prior-review snapshots are written.
// The zero value writes snapshots under the builder repo using that repo's
// snapshot_dir config. Set RepoPath to write under a different checkout, and
// ConfigRepoPath to resolve snapshot_dir from a trusted checkout.
type SnapshotTarget struct {
	IgnoreRepoConfig bool // Use the default snapshot directory and host prompt threshold.
	RepoPath         string
	ConfigRepoPath   string
}

// BuildWithSnapshot builds a review prompt with optional prior-review documents
// and prepares the complete prompt for inline or file transport.
func (b *Builder) BuildWithSnapshot(gitRef string, contextCount int, agentName, reviewType, minSeverity string, excludes []string) (SnapshotResult, error) {
	return b.BuildWithSnapshotTarget(gitRef, contextCount, agentName, reviewType, minSeverity, excludes, SnapshotTarget{})
}

// BuildWithSnapshotTarget is like BuildWithSnapshot, but lets callers place the
// snapshot under a different checkout while preserving trusted config resolution.
func (b *Builder) BuildWithSnapshotTarget(
	gitRef string, contextCount int, agentName, reviewType, minSeverity string,
	excludes []string, target SnapshotTarget,
) (result SnapshotResult, err error) {
	defer func() {
		if err != nil && result.Cleanup != nil {
			result.Cleanup()
			result = SnapshotResult{}
		}
	}()

	var priorReviewsFile string
	if reviews, readErr := b.decoratePriorRange(b.priorRangeReviewsForRef(gitRef, contextCount)); readErr != nil {
		return result, readErr
	} else if len(reviews) > 0 {
		priorReviewsFile, result.Cleanup, err = b.writePriorRangeReviewsSnapshot(reviews, target)
		if err != nil {
			return result, err
		}
	}
	text, err := b.buildWithOpts(gitRef, contextCount, agentName, reviewType, buildOpts{
		minSeverity: minSeverity, priorRangeReviewsFile: &priorReviewsFile,
	})
	if err != nil {
		return result, err
	}
	text, evidenceCleanup, err := b.AppendBinaryEvidence(text, gitRef, excludes, target)
	if err != nil {
		return result, err
	}
	result.Cleanup = joinCleanups(evidenceCleanup, result.Cleanup)
	prepared, err := b.Prepare(text, target)
	if err != nil {
		return result, err
	}
	prepared.Cleanup = joinCleanups(prepared.Cleanup, result.Cleanup)
	return prepared, nil
}

// joinCleanups runs each non-nil cleanup in order. It returns nil if none is set.
func joinCleanups(cleanups ...func()) func() {
	var set []func()
	for _, cleanup := range cleanups {
		if cleanup != nil {
			set = append(set, cleanup)
		}
	}
	if len(set) == 0 {
		return nil
	}
	return func() {
		for _, cleanup := range set {
			cleanup()
		}
	}
}

// WriteDiffSnapshot writes the full diff for a git ref to a repo-local temp
// file. The file intentionally lives outside .git so sandboxed agents can read
// it without inlining oversized diffs into the submitted prompt.
func (b *Builder) WriteDiffSnapshot(gitRef string, excludes []string) (string, func(), error) {
	return b.WriteDiffSnapshotTarget(gitRef, excludes, SnapshotTarget{})
}

// WriteDiffSnapshotTarget is like WriteDiffSnapshot, but writes the snapshot
// under target.RepoPath while resolving snapshot_dir from target.ConfigRepoPath.
func (b *Builder) WriteDiffSnapshotTarget(gitRef string, excludes []string, target SnapshotTarget) (string, func(), error) {
	var (
		fullDiff string
		err      error
	)
	if git.IsRange(gitRef) {
		fullDiff, err = git.GetRangeDiffCtx(b.context(), b.repoPath, gitRef, excludes...)
	} else {
		fullDiff, err = git.GetDiffCtx(b.context(), b.repoPath, gitRef, excludes...)
	}
	if err != nil {
		return "", nil, fmt.Errorf("capture diff: %w", err)
	}
	if fullDiff == "" {
		return "", nil, fmt.Errorf("diff is empty")
	}
	return b.writeExternalDiffSnapshotTarget(fullDiff, target)
}

func (b *Builder) writeExternalDiffSnapshotTarget(diff string, target SnapshotTarget) (string, func(), error) {
	repoPath, snapshotRoot, err := b.resolveSnapshotTarget(target)
	if err != nil {
		return "", nil, err
	}
	return writeExternalDiffSnapshot(repoPath, snapshotRoot, diff)
}

func (b *Builder) resolveSnapshotTarget(target SnapshotTarget) (string, string, error) {
	repoPath := target.RepoPath
	if repoPath == "" {
		repoPath = b.repoPath
	}
	configRepoPath := target.ConfigRepoPath
	if configRepoPath == "" {
		configRepoPath = b.resolvedConfigRepoPath()
	}
	if target.IgnoreRepoConfig {
		return repoPath, filepath.Join(repoPath, config.DefaultSnapshotDir), nil
	}
	configuredRoot, err := config.ResolveSnapshotDir(configRepoPath)
	if err != nil {
		return "", "", fmt.Errorf("resolve snapshot dir: %w", err)
	}
	rel, err := filepath.Rel(configRepoPath, configuredRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve snapshot dir relative path: %w", err)
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("snapshot_dir must be under the config repo root: %s", configuredRoot)
	}
	return repoPath, filepath.Join(repoPath, rel), nil
}

func writeExternalDiffSnapshot(repoPath, snapshotRoot, diff string) (string, func(), error) {
	return writeExternalSnapshot(repoPath, snapshotRoot, "roborev-snapshot-content.diff", diff)
}

func writeExternalSnapshot(repoPath, snapshotRoot, filename, content string) (string, func(), error) {
	dir, cleanup, err := createSnapshotDir(repoPath, snapshotRoot)
	if err != nil {
		return "", nil, err
	}
	snapshotFile := filepath.Join(dir, filename)
	if err := writeSnapshotFile(snapshotFile, []byte(content)); err != nil {
		cleanup()
		return "", nil, err
	}
	return snapshotFile, cleanup, nil
}

// createSnapshotDir creates a private, ignored snapshot directory under
// snapshotRoot. Stale cleanup skips it until the returned cleanup runs.
func createSnapshotDir(repoPath, snapshotRoot string) (string, func(), error) {
	if err := validateSnapshotRoot(repoPath, snapshotRoot); err != nil {
		return "", nil, err
	}
	if err := ensureSnapshotRootIgnored(repoPath, snapshotRoot); err != nil {
		return "", nil, fmt.Errorf("ensure snapshot dir ignored: %w", err)
	}
	if err := os.MkdirAll(snapshotRoot, 0o755); err != nil {
		return "", nil, fmt.Errorf("create snapshot root: %w", err)
	}
	if err := validateSnapshotRoot(repoPath, snapshotRoot); err != nil {
		return "", nil, err
	}
	snapshotLifecycleMu.Lock()
	dir, err := os.MkdirTemp(snapshotRoot, "roborev-snapshot-*")
	if err != nil {
		snapshotLifecycleMu.Unlock()
		return "", nil, fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := writeSnapshotMarker(dir); err != nil {
		os.RemoveAll(dir)
		snapshotLifecycleMu.Unlock()
		return "", nil, fmt.Errorf("write snapshot marker: %w", err)
	}
	unregister := registerActiveSnapshot(dir)
	snapshotLifecycleMu.Unlock()
	return dir, func() {
		os.RemoveAll(dir)
		unregister()
	}, nil
}

func writeSnapshotFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create snapshot: %w", err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write snapshot: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close snapshot: %w", closeErr)
	}
	return nil
}

func writeSnapshotMarker(dir string) error {
	return os.WriteFile(filepath.Join(dir, snapshotMarkerFile), []byte("roborev snapshot\n"), 0o600)
}

func registerActiveSnapshot(dir string) func() {
	activeSnapshotDirs.Store(dir, struct{}{})
	return func() {
		activeSnapshotDirs.Delete(dir)
	}
}

func isActiveSnapshotLocked(dir string) bool {
	_, ok := activeSnapshotDirs.Load(dir)
	return ok
}

func snapshotIsActive(dir string) bool {
	snapshotLifecycleMu.Lock()
	defer snapshotLifecycleMu.Unlock()
	return isActiveSnapshotLocked(dir)
}

func validateSnapshotRoot(repoPath, snapshotRoot string) error {
	if err := git.ValidateRepoLocalPathNoSymlinks(repoPath, snapshotRoot); err != nil {
		return fmt.Errorf("validate snapshot dir: %w", err)
	}
	if err := git.EnsureNoTrackedFilesUnder(repoPath, snapshotRoot); err != nil {
		return fmt.Errorf("validate snapshot dir: %w", err)
	}
	return nil
}

func ensureSnapshotRootIgnored(repoPath, snapshotRoot string) error {
	pattern, probe, err := git.IgnorePatternForDir(repoPath, snapshotRoot)
	if err != nil {
		return err
	}
	ignored, err := git.CheckIgnoreNoIndex(repoPath, probe)
	if err != nil {
		return err
	}
	if ignored {
		return nil
	}
	if err := git.EnsureLocalExcludePattern(repoPath, pattern); err != nil {
		return err
	}
	ignored, err = git.CheckIgnoreNoIndex(repoPath, probe)
	if err != nil {
		return err
	}
	if !ignored {
		return fmt.Errorf("snapshot dir %s is still not ignored after updating git exclude", snapshotRoot)
	}
	return nil
}

// CleanupStaleSnapshots removes old roborev snapshot directories from the
// repo-local snapshot root. It is best-effort cleanup for daemon crashes or
// process exits that happen before per-job cleanup runs.
func (b *Builder) CleanupStaleSnapshots(olderThan time.Duration) error {
	if olderThan <= 0 {
		olderThan = DefaultStaleSnapshotAge
	}
	repoPath, snapshotRoot, err := b.resolveSnapshotTarget(SnapshotTarget{
		RepoPath:       b.repoPath,
		ConfigRepoPath: b.resolvedConfigRepoPath(),
	})
	if err != nil {
		return err
	}
	if err := validateSnapshotRoot(repoPath, snapshotRoot); err != nil {
		return err
	}
	entries, err := os.ReadDir(snapshotRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read snapshot root: %w", err)
	}
	cutoff := time.Now().Add(-olderThan)
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "roborev-snapshot-") {
			continue
		}
		path := filepath.Join(snapshotRoot, entry.Name())
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("stat snapshot dir %s: %w", path, err))
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if snapshotIsActive(path) {
			continue
		}
		if _, err := os.Stat(filepath.Join(path, snapshotMarkerFile)); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("stat snapshot marker %s: %w", path, err))
			continue
		}
		hasTrackedFiles, err := git.HasTrackedFilesUnder(repoPath, path)
		if err != nil {
			errs = append(errs, fmt.Errorf("check tracked files under snapshot dir %s: %w", path, err))
			continue
		}
		if hasTrackedFiles {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, fmt.Errorf("remove stale snapshot dir %s: %w", path, err))
			continue
		}
	}
	return errors.Join(errs...)
}

// BuildDirtyWithSnapshot builds and prepares a complete dirty review prompt.
func (b *Builder) BuildDirtyWithSnapshot(diff string, contextCount int, agentName, reviewType, minSeverity string) (SnapshotResult, error) {
	return b.BuildDirtyWithSnapshotTarget(diff, contextCount, agentName, reviewType, minSeverity, SnapshotTarget{})
}

// BuildDirtyWithSnapshotAndFiles is like BuildDirtyWithSnapshot, but includes
// unfiltered dirty file names so metadata for excluded lockfiles/checksums can
// still be summarized.
func (b *Builder) BuildDirtyWithSnapshotAndFiles(
	diff string, changedFiles []string, contextCount int, agentName, reviewType, minSeverity string,
) (SnapshotResult, error) {
	return b.BuildDirtyWithSnapshotTargetAndFiles(diff, changedFiles, contextCount, agentName, reviewType, minSeverity, SnapshotTarget{})
}

// BuildDirtyWithSnapshotTarget is like BuildDirtyWithSnapshot, but lets callers
// place the snapshot under a different checkout while preserving trusted config
// resolution.
func (b *Builder) BuildDirtyWithSnapshotTarget(
	diff string, contextCount int, agentName, reviewType, minSeverity string, target SnapshotTarget,
) (SnapshotResult, error) {
	return b.BuildDirtyWithSnapshotTargetAndFiles(diff, nil, contextCount, agentName, reviewType, minSeverity, target)
}

// BuildDirtyWithSnapshotTargetAndFiles is like BuildDirtyWithSnapshotTarget,
// but includes unfiltered dirty file names for dependency metadata summaries.
func (b *Builder) BuildDirtyWithSnapshotTargetAndFiles(
	diff string, changedFiles []string, contextCount int, agentName, reviewType, minSeverity string, target SnapshotTarget,
) (SnapshotResult, error) {
	p, err := b.BuildDirtyWithFiles(diff, changedFiles, contextCount, agentName, reviewType, minSeverity)
	if err != nil {
		return SnapshotResult{}, err
	}
	return b.Prepare(p, target)
}

// BuildDirty constructs a review prompt for uncommitted (dirty) changes.
// The diff is provided directly since it was captured at enqueue time.
// reviewType selects the system prompt variant (e.g., "security"); any default alias (see config.IsDefaultReviewType) uses the standard prompt, and "exhaustive" adds a size-scaled instruction to it.
func (b *Builder) BuildDirty(diff string, contextCount int, agentName, reviewType, minSeverity string) (string, error) {
	return b.BuildDirtyWithFiles(diff, nil, contextCount, agentName, reviewType, minSeverity)
}

// BuildDirtyWithFiles constructs a dirty review prompt and includes unfiltered
// dirty file names for dependency metadata summaries. The diff itself may have
// review exclusions applied.
func (b *Builder) BuildDirtyWithFiles(diff string, changedFiles []string, contextCount int, agentName, reviewType, minSeverity string) (string, error) {
	result, err := b.BuildDirtyResult(diff, changedFiles, contextCount, agentName, reviewType, minSeverity)
	return result.Prompt, err
}

// BuildDirtyResult retains the custom rubric used for a dirty review.
func (b *Builder) BuildDirtyResult(diff string, changedFiles []string, contextCount int, agentName, reviewType, minSeverity string) (BuildResult, error) {
	var result BuildResult
	text, err := b.buildDirtyResult(diff, changedFiles, contextCount, agentName, reviewType, minSeverity, &result)
	result.Prompt = text
	return result, err
}

func (b *Builder) buildDirtyResult(diff string, changedFiles []string, contextCount int, agentName, reviewType, minSeverity string, result *BuildResult) (string, error) {
	if b.binaryEvidence {
		return "", ErrBinaryEvidenceDirty
	}
	ctx, err := b.newPromptBuildContext(agentName, reviewType, minSeverity, "dirty", optionalSectionsView{}, result)
	if err != nil {
		return "", err
	}
	ctx.optional.DependencyMetadata = buildDependencyMetadataSection(changedFiles)
	ctx.optional.Toolchain = buildToolchainSection(b.repoPath, "", changedFiles)

	ctx.optional.ProjectGuidelines = buildProjectGuidelinesSectionView(
		LoadGuidelinesLocal(b.resolvedConfigRepoPath(), b.globalCfg),
	)

	// Uncommitted changes have no commit messages, so "current" mode has no
	// refs to resolve; "open" mode still lists open katas.
	kataView, err := b.resolveKataContext(nil)
	if err != nil {
		return "", err
	}
	ctx.optional.KataContext = kataView

	// Get previous reviews for context (use HEAD as reference point)
	if contextCount > 0 && b.db != nil {
		headSHA, err := gitrepo.Resolve(b.context(), b.repoPath, "HEAD")
		if b.context().Err() != nil {
			return "", fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
		}
		if err == nil {
			contexts, err := b.getPreviousReviewContexts(headSHA, contextCount)
			if errors.Is(err, ErrKataContextFatal) {
				return "", err
			}
			if err == nil && len(contexts) > 0 {
				ctx.optional.PreviousReviews = orderedPreviousReviewViews(contexts)
			}
		}
	}

	inlineDiff, err := renderInlineDiff(diff)
	if err != nil {
		return "", err
	}
	body, err := renderDirtyPromptContext(templateContextFromDirtyView(dirtyPromptView{
		Optional: ctx.optional,
		Current:  dirtyChangesSectionView{Description: "The following changes have not yet been committed."},
		Diff:     diffSectionView{Heading: "### Diff", Body: inlineDiff},
	}))
	if err != nil {
		return "", err
	}
	return ctx.requiredPrefix + body + exhaustiveInstruction(reviewType, diff), nil
}

func fitPrefixWithSuffixVariants(prefix string, limit int, variants ...string) (string, error) {
	if limit <= 0 {
		return "", fmt.Errorf("prompt limit must be positive, got %d", limit)
	}
	if len(variants) == 0 {
		return truncateUTF8(prefix, limit), nil
	}
	for _, variant := range variants {
		if len(prefix)+len(variant) <= limit {
			return prefix + variant, nil
		}
	}
	shortest := variants[len(variants)-1]
	if len(shortest) > limit {
		return "", fmt.Errorf("required prompt suffix is %d bytes but prompt limit is %d bytes", len(shortest), limit)
	}
	return truncateUTF8(prefix, limit-len(shortest)) + shortest, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func hardCapPrompt(prompt string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(prompt) <= limit {
		return prompt
	}
	return truncateUTF8(prompt, limit)
}

type buildOpts struct {
	// nil defers review-document creation until a prebuilt prompt is executed.
	// A non-nil value supplies the prepared path, or an empty string for no history.
	priorRangeReviewsFile *string
	result                *BuildResult
	additionalContext     string
	// minSeverity is accepted for call-site symmetry. The threshold is applied
	// after the review runs and is never shown to the agent.
	// instruction into the system prompt.
	minSeverity string
}

type promptBuildContext struct {
	requiredPrefix string
	optional       optionalSectionsView
}

func (b *Builder) newPromptBuildContext(agentName, reviewType, minSeverity, defaultPromptType string, optional optionalSectionsView, result *BuildResult) (promptBuildContext, error) {
	promptType := defaultPromptType
	if !config.IsGeneralReviewType(reviewType) {
		promptType = reviewType
	}
	if promptType == config.ReviewTypeDesign {
		promptType = "design-review"
	}
	systemPrompt, custom, rubric, err := b.resolveSystemPromptWithRubric(
		agentName, reviewType, promptType, result,
	)
	if err != nil {
		return promptBuildContext{}, err
	}
	if custom && result != nil {
		result.setRubric(rubric)
	}
	requiredPrefix := systemPrompt
	if !custom && b.structuredOutput {
		requiredPrefix += structuredReviewOutputInstruction
	}
	requiredPrefix += "\n"
	return promptBuildContext{
		requiredPrefix: requiredPrefix,
		optional:       optional,
	}, nil
}

func defaultOptionalSections(ctx context.Context, repoPath string, globalCfg *config.Config, additionalContext string) optionalSectionsView {
	return optionalSectionsView{
		ProjectGuidelines: buildProjectGuidelinesSectionView(LoadGuidelinesWithConfig(ctx, repoPath, globalCfg)),
		AdditionalContext: buildAdditionalContextSection(additionalContext),
	}
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderShellCommand(args ...string) string {
	var quoted []string
	for _, arg := range args {
		if needsShellQuoting(arg) {
			quoted = append(quoted, shellQuote(arg))
			continue
		}
		quoted = append(quoted, arg)
	}
	return stripInlineCodeBreakers(strings.Join(quoted, " "))
}

// stripInlineCodeBreakers removes characters that would break an enclosing
// Markdown inline code span. Command strings produced here are only used
// for display inside prompts (never executed), so dropping a backtick or
// control character from a rare git ref is preferable to letting
// user-controlled input escape the code span and inject text into the
// surrounding prompt.
func stripInlineCodeBreakers(s string) string {
	if !strings.ContainsAny(s, "`\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '`' || r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func needsShellQuoting(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case strings.ContainsRune("@%_+=:,./-~", r):
		default:
			return true
		}
	}
	return false
}

type rangeMetadataLoss struct {
	RemovedEntries     int
	BlankedSubject     int
	DroppedPullRequest int
	TrimmedOptional    int
}

func compareRangeMetadataLoss(a, b rangeMetadataLoss) int {
	switch {
	case a.RemovedEntries != b.RemovedEntries:
		return a.RemovedEntries - b.RemovedEntries
	case a.BlankedSubject != b.BlankedSubject:
		return a.BlankedSubject - b.BlankedSubject
	case a.DroppedPullRequest != b.DroppedPullRequest:
		return a.DroppedPullRequest - b.DroppedPullRequest
	default:
		return a.TrimmedOptional - b.TrimmedOptional
	}
}

func measureOptionalSectionsLoss(original, trimmed ReviewOptionalContext) int {
	loss := 0
	if len(original.PreviousAttempts) > 0 && len(trimmed.PreviousAttempts) == 0 {
		loss++
	}
	if len(original.InRangeReviews) > 0 && len(trimmed.InRangeReviews) == 0 {
		loss++
	}
	if original.PriorRangeReviewsFile != "" && trimmed.PriorRangeReviewsFile == "" {
		loss++
	}
	if len(original.PreviousReviews) > 0 && len(trimmed.PreviousReviews) == 0 {
		loss++
	}
	if original.AdditionalContext != "" && trimmed.AdditionalContext == "" {
		loss++
	}
	if original.ProjectGuidelines != nil && trimmed.ProjectGuidelines == nil {
		loss++
	}
	if original.KataContext != nil && trimmed.KataContext == nil {
		loss++
	}
	return loss
}

func measureRangeMetadataLoss(original, trimmed TemplateContext) rangeMetadataLoss {
	if original.Review == nil || trimmed.Review == nil || original.Review.Subject.Range == nil || trimmed.Review.Subject.Range == nil {
		return rangeMetadataLoss{}
	}
	loss := rangeMetadataLoss{
		RemovedEntries:  len(original.Review.Subject.Range.Entries) - len(trimmed.Review.Subject.Range.Entries),
		TrimmedOptional: measureOptionalSectionsLoss(original.Review.Optional, trimmed.Review.Optional),
	}
	if original.Review.Subject.Range.PullRequest != nil && trimmed.Review.Subject.Range.PullRequest == nil {
		loss.DroppedPullRequest = 1
	}
	for i := range trimmed.Review.Subject.Range.Entries {
		if i >= len(original.Review.Subject.Range.Entries) {
			break
		}
		if original.Review.Subject.Range.Entries[i].Subject != "" && trimmed.Review.Subject.Range.Entries[i].Subject == "" {
			loss.BlankedSubject++
		}
	}
	return loss
}

func selectRichestRangePromptView(limit int, view TemplateContext, variants []diffSectionView) (TemplateContext, error) {
	fallback := view.Clone()
	if len(variants) > 0 && fallback.Review != nil {
		fallback.Review.Diff = DiffContext{Heading: variants[len(variants)-1].Heading, Body: variants[len(variants)-1].Body}
		fallback.Review.Fallback = fallbackContextFromDiffSection(variants[len(variants)-1])
	}
	var (
		best     TemplateContext
		bestLoss rangeMetadataLoss
		haveBest bool
	)
	for _, variant := range variants {
		candidate := view.Clone()
		if candidate.Review != nil {
			candidate.Review.Diff = DiffContext{Heading: variant.Heading, Body: variant.Body}
			candidate.Review.Fallback = fallbackContextFromDiffSection(variant)
		}
		trimmed, body, err := trimRangePromptContext(limit, candidate)
		if err != nil {
			return TemplateContext{}, err
		}
		fallback = trimmed
		if len(body) > limit {
			continue
		}
		loss := measureRangeMetadataLoss(view, trimmed)
		if !haveBest || compareRangeMetadataLoss(loss, bestLoss) < 0 {
			best = trimmed
			bestLoss = loss
			haveBest = true
		}
	}
	if haveBest {
		return best, nil
	}
	return fallback, nil
}

// buildSinglePrompt constructs a prompt for a single commit
func (b *Builder) buildSinglePrompt(sha string, contextCount int, agentName, reviewType string, opts buildOpts) (string, error) {
	ctx, err := b.newPromptBuildContext(agentName, reviewType, opts.minSeverity, "review", defaultOptionalSections(b.context(), b.resolvedConfigRepoPath(), b.globalCfg, opts.additionalContext), opts.result)
	if err != nil {
		return "", err
	}

	// Get previous reviews if requested
	if contextCount > 0 && b.db != nil {
		contexts, err := b.getPreviousReviewContexts(sha, contextCount)
		if errors.Is(err, ErrKataContextFatal) {
			return "", err
		}
		if err == nil && len(contexts) > 0 {
			ctx.optional.PreviousReviews = orderedPreviousReviewViews(contexts)
		}
	}

	// Include previous review attempts for this same commit (for re-reviews)
	attempts, err := b.previousAttemptContexts(sha)
	if err != nil {
		return "", err
	}
	ctx.optional.PreviousAttempts = previousAttemptViewsFromContexts(attempts)
	if files, err := git.DiffPathsCtx(b.context(), b.repoPath, sha, nil); err == nil {
		ctx.optional.DependencyMetadata = buildDependencyMetadataSection(files)
		ctx.optional.Toolchain = buildToolchainSection(b.repoPath, sha, files)
	}

	// Current commit section
	shortSHA := gitrepo.ShortSHA(sha)

	// Get commit info
	info, err := git.GetCommitInfoCtx(b.context(), b.repoPath, sha)
	if err != nil {
		return "", fmt.Errorf("get commit info: %w", err)
	}

	kataView, err := b.resolveKataContext([]string{info.Subject + "\n\n" + info.Body})
	if err != nil {
		return "", err
	}
	ctx.optional.KataContext = kataView
	ctx.optional.SessionContext = b.resolveSessionContext([]sessionInput{{SHA: info.SHA, Message: info.Subject + "\n\n" + info.Body}})

	currentView := currentCommitSectionView{
		Commit:  shortSHA,
		Subject: escapeXML(info.Subject),
		Author:  escapeXML(info.Author),
		Message: escapeXML(info.Body),
	}
	diff, err := git.GetDiffCtx(b.context(), b.repoPath, sha, b.resolveExcludes(reviewType)...)
	if err != nil {
		return "", fmt.Errorf("get diff: %w", err)
	}
	inlineDiff, err := renderInlineDiff(diff)
	if err != nil {
		return "", err
	}
	body, err := renderSinglePromptContext(templateContextFromSingleView(singlePromptView{
		Optional: ctx.optional, Current: currentView,
		Diff: diffSectionView{Heading: "### Diff", Body: inlineDiff},
	}))
	if err != nil {
		return "", err
	}
	return ctx.requiredPrefix + body + exhaustiveInstruction(reviewType, diff), nil
}

// buildRangePrompt constructs a prompt for a commit range
func (b *Builder) buildRangePrompt(rangeRef string, contextCount int, agentName, reviewType string, opts buildOpts) (string, error) {
	ctx, err := b.newPromptBuildContext(agentName, reviewType, opts.minSeverity, "range", defaultOptionalSections(b.context(), b.resolvedConfigRepoPath(), b.globalCfg, opts.additionalContext), opts.result)
	if err != nil {
		return "", err
	}

	var rangeStart string
	// Get previous reviews from before the range start
	if contextCount > 0 && b.db != nil {
		startSHA, err := git.GetRangeStartCtx(b.context(), b.repoPath, rangeRef)
		if b.context().Err() != nil {
			return "", fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
		}
		if err == nil {
			rangeStart = startSHA
			contexts, err := b.getPreviousReviewContexts(startSHA, contextCount)
			if errors.Is(err, ErrKataContextFatal) {
				return "", err
			}
			if err == nil && len(contexts) > 0 {
				ctx.optional.PreviousReviews = orderedPreviousReviewViews(contexts)
			}
		}
	}

	// Include previous review attempts for this same range (for re-reviews)
	attempts, err := b.previousAttemptContexts(rangeRef)
	if err != nil {
		return "", err
	}
	ctx.optional.PreviousAttempts = previousAttemptViewsFromContexts(attempts)

	// Get commits in range
	commits, err := git.GetRangeCommitsCtx(b.context(), b.repoPath, rangeRef)
	if err != nil {
		return "", fmt.Errorf("get range commits: %w", err)
	}
	if files, err := git.DiffPathsCtx(b.context(), b.repoPath, rangeRef, nil); err == nil {
		ctx.optional.DependencyMetadata = buildDependencyMetadataSection(files)
		ctx.optional.Toolchain = buildToolchainSection(b.repoPath, rangeRef, files)
	}
	if opts.priorRangeReviewsFile != nil {
		ctx.optional.PriorRangeReviewsFile = *opts.priorRangeReviewsFile
	} else if rangeStart != "" && b.repoID > 0 && len(commits) > 0 {
		// Stored prompts defer historical lookup to the worker. Searching here
		// blocks CI scheduling and repeats the same lookup at execution time.
		ctx.optional.PriorRangeReviewsFile = PriorRangeReviewsFilePathPlaceholder
	}

	// Include per-commit reviews for commits inside the range so the agent
	// can avoid re-raising issues that were already surfaced.
	inRange, err := b.lookupReviewContexts(commits, true)
	if err != nil {
		return "", err
	}
	ctx.optional.InRangeReviews = inRangeReviewViews(inRange)

	entries := make([]commitRangeEntryView, 0, len(commits))
	var kataMessages []string
	var sessionInputs []sessionInput
	for _, commitSHA := range commits {
		short := gitrepo.ShortSHA(commitSHA)
		info, err := git.GetCommitInfoCtx(b.context(), b.repoPath, commitSHA)
		if err == nil {
			entries = append(entries, commitRangeEntryView{
				Commit:  short,
				Subject: escapeXML(info.Subject),
				Message: escapeXML(strings.TrimSpace(info.Body)),
			})
			kataMessages = append(kataMessages, info.Subject+"\n\n"+info.Body)
			sessionInputs = append(sessionInputs, sessionInput{SHA: info.SHA, Message: info.Subject + "\n\n" + info.Body})
			continue
		}
		entries = append(entries, commitRangeEntryView{Commit: short})
	}
	kataView, err := b.resolveKataContext(kataMessages)
	if err != nil {
		return "", err
	}
	ctx.optional.KataContext = kataView
	ctx.optional.SessionContext = b.resolveSessionContext(sessionInputs)
	currentView := commitRangeSectionView{Count: len(commits), PullRequest: b.pullRequestContext(), Entries: entries}
	diff, err := git.GetRangeDiffCtx(b.context(), b.repoPath, rangeRef, b.resolveExcludes(reviewType)...)
	if err != nil {
		return "", fmt.Errorf("get diff: %w", err)
	}
	inlineDiff, err := renderInlineDiff(diff)
	if err != nil {
		return "", err
	}
	body, err := renderRangePromptContext(templateContextFromRangeView(rangePromptView{
		Optional: ctx.optional, Current: currentView,
		Diff: diffSectionView{Heading: "### Combined Diff", Body: inlineDiff},
	}))
	if err != nil {
		return "", err
	}
	return ctx.requiredPrefix + body + exhaustiveInstruction(reviewType, diff), nil
}

// PullRequestBlock renders escaped PR metadata as context-only data.
func PullRequestBlock(pr PullRequest) string {
	ctx := (&Builder{pullRequest: pr}).pullRequestContext()
	if ctx == nil {
		return ""
	}
	var block strings.Builder
	if err := promptTemplates.ExecuteTemplate(&block, "pull_request_context", ctx); err != nil {
		panic(err) // The embedded template and its context have fixed types.
	}
	return block.String()
}

func (b *Builder) pullRequestContext() *PullRequestContext {
	title := strings.TrimSpace(b.pullRequest.Title)
	description := strings.TrimSpace(strings.ReplaceAll(b.pullRequest.Description, "\r\n", "\n"))
	if title == "" && description == "" {
		return nil
	}
	return &PullRequestContext{Title: escapeXML(title), Description: escapeXML(description)}
}

func buildProjectGuidelinesSectionView(guidelines string) *markdownSectionView {
	trimmed := strings.TrimSpace(guidelines)
	if trimmed == "" {
		return nil
	}
	return &markdownSectionView{
		Heading: "## Project Guidelines",
		Body:    trimmed,
	}
}

// Kata section intros by resolution mode. Current-mode issues were
// explicitly referenced by commit messages, so they are authoritative
// intent; open-mode issues are the whole open backlog and may be
// unrelated to the change under review.
const (
	kataIntroCurrent = "The kata issue(s) below are referenced by this change and are the authoritative task description. Treat them as the source of truth for intent. Raise as high-priority findings: (a) code that diverges from or omits what a kata specifies, and (b) contradictions between the change and a kata, or across multiple katas."
	kataIntroOpen    = "The kata issue(s) below are the open tasks in this project's tracker, included as background context. They may be unrelated to this change. Use them to understand intent where relevant; do not raise findings merely because this change does not address an open kata."
)

func buildKataContextSectionView(issues []kata.Issue, notes []string, maxChars int, mode string) *markdownSectionView {
	if len(issues) == 0 && len(notes) == 0 {
		return nil
	}
	var b strings.Builder
	for _, n := range notes {
		b.WriteString("> ")
		b.WriteString(n)
		b.WriteString("\n")
	}
	if len(notes) > 0 && len(issues) > 0 {
		b.WriteString("\n")
	}
	for i, issue := range issues {
		if i > 0 {
			b.WriteString("\n")
		}
		ref := issue.QualifiedID
		if ref == "" {
			ref = issue.ShortID
		}
		fmt.Fprintf(&b, "### %s — %s", ref, issue.Title)
		if issue.Status != "" {
			fmt.Fprintf(&b, " (%s)", issue.Status)
		}
		b.WriteString("\n\n")
		if body := strings.TrimSpace(issue.Body); body != "" {
			b.WriteString(body)
			b.WriteString("\n")
		}
	}
	body := strings.TrimSpace(b.String())
	if body == "" {
		return nil
	}
	if maxChars > 0 && len(body) > maxChars {
		body = strings.TrimSpace(truncateUTF8(body, maxChars)) + "\n\n_[kata context truncated]_"
	}
	intro := kataIntroCurrent
	if mode == config.KataModeOpen {
		intro = kataIntroOpen
	}
	return &markdownSectionView{Heading: "## Task Context (kata)", Body: intro + "\n\n" + body}
}

// resolveKataContext populates the optional KataContext section when
// configured. It returns an error only for context cancellation, so a
// canceled review aborts prompt construction instead of proceeding.
func (b *Builder) resolveKataContext(messages []string) (*markdownSectionView, error) {
	if b.kataClient == nil {
		return nil, nil
	}
	kc := config.ResolveKataContext(b.resolvedConfigRepoPath(), b.globalCfg)
	if kc.Mode == config.KataModeOff {
		return nil, nil
	}
	res, err := kata.ResolveContext(b.context(), b.kataClient, kc.Mode, messages)
	if err != nil {
		return nil, fmt.Errorf("resolve kata context: %w", err)
	}
	for _, err := range res.Errs {
		log.Printf("kata context (repo %s, mode %s): %v", b.resolvedConfigRepoPath(), kc.Mode, err)
	}
	return buildKataContextSectionView(res.Issues, res.Notes, kc.MaxChars, kc.Mode), nil
}

func buildAdditionalContextSection(additionalContext string) string {
	trimmed := strings.TrimSpace(additionalContext)
	if trimmed == "" {
		return ""
	}
	return trimmed + "\n\n"
}

func orderedPreviousReviewViews(contexts []HistoricalReviewContext) []previousReviewView {
	ordered := make([]HistoricalReviewContext, 0, len(contexts))
	for _, v := range slices.Backward(contexts) {
		ordered = append(ordered, v)
	}
	return previousReviewViews(ordered)
}

type loadedGuidelines struct {
	text            string
	configured      bool
	supersedeGlobal bool
}

// reviewMDFile is the repo-root file Claude Code's Code Review
// auto-discovers for review-only instructions. roborev reads it as a
// backup for .roborev.toml's review_guidelines so one committed file can
// drive both reviewers; review_guidelines still wins when it is set.
const reviewMDFile = "REVIEW.md"

// withReviewMD backfills guidelines from REVIEW.md when the repo config
// omits review_guidelines. read is deferred so repos that define the key
// never pay for the lookup.
func withReviewMD(g loadedGuidelines, read func() string) loadedGuidelines {
	if !g.configured {
		g.text = read()
	}
	return g
}

// reviewMDFromRef reads REVIEW.md at a git ref. The file is optional, so
// absence is not an error; anything else means a committed policy file was
// dropped, which is worth a log line rather than a silent empty prompt.
func reviewMDFromRef(repoPath, ref string) string {
	data, err := git.ReadFile(context.Background(), repoPath, ref, reviewMDFile)
	if err != nil {
		if !git.IsMissingPathError(err) {
			log.Printf("prompt: failed to read %s from %s: %v", reviewMDFile, ref, err)
		}
		return ""
	}
	return string(data)
}

// reviewMDFromDisk reads REVIEW.md from the working tree, for the same
// local/dirty paths that read .roborev.toml off disk.
func reviewMDFromDisk(repoPath string) string {
	data, err := os.ReadFile(filepath.Join(repoPath, reviewMDFile))
	if err != nil {
		return ""
	}
	return string(data)
}

// LoadGuidelines loads repo review guidelines from the repo's default
// branch, falling back to filesystem config when the default branch
// has no .roborev.toml.
func LoadGuidelines(ctx context.Context, repoPath string) string {
	return loadRepoGuidelines(ctx, repoPath).text
}

// LoadGuidelinesWithConfig merges global review guidelines with repo
// guidelines. Repo guidelines append to global guidelines by default;
// review_guidelines_supersede_global in repo config disables the global
// guidelines for that repo.
func LoadGuidelinesWithConfig(ctx context.Context, repoPath string, globalCfg *config.Config) string {
	repo := loadRepoGuidelines(ctx, repoPath)
	return mergeGuidelines(globalGuidelines(globalCfg), repo.text, repo.supersedeGlobal)
}

// LoadGuidelinesLocal is like LoadGuidelinesWithConfig, but reads repo
// guidelines from the working tree. Use it for dirty/local agent prompts
// where the user's current local config is expected to apply.
func LoadGuidelinesLocal(repoPath string, globalCfg *config.Config) string {
	var repo loadedGuidelines
	if fsCfg, err := config.LoadRepoConfig(repoPath); err == nil && fsCfg != nil {
		repo = loadedGuidelines{
			text:            fsCfg.ReviewGuidelines,
			configured:      strings.TrimSpace(fsCfg.ReviewGuidelines) != "" || !fsCfg.UsesReviewMDFallback(),
			supersedeGlobal: fsCfg.ReviewGuidelinesSupersedeGlobal,
		}
	}
	repo = withReviewMD(repo, func() string { return reviewMDFromDisk(repoPath) })
	return mergeGuidelines(globalGuidelines(globalCfg), repo.text, repo.supersedeGlobal)
}

func globalGuidelines(globalCfg *config.Config) string {
	if globalCfg == nil {
		return ""
	}
	return globalCfg.ReviewGuidelines
}

func mergeGuidelines(global, repo string, repoSupersedesGlobal bool) string {
	global = strings.TrimSpace(global)
	repo = strings.TrimSpace(repo)
	if repoSupersedesGlobal {
		return repo
	}
	switch {
	case global == "":
		return repo
	case repo == "":
		return global
	default:
		return global + "\n\n" + repo
	}
}

func loadRepoGuidelines(ctx context.Context, repoPath string) loadedGuidelines {
	// REVIEW.md comes from the same place as .roborev.toml: the default
	// branch when one resolves, so an untrusted branch cannot supply review
	// instructions; the working tree only in a repo with no default branch,
	// where the filesystem config read below is already the only source.
	readReviewMD := func() string { return reviewMDFromDisk(repoPath) }

	// Load review guidelines from the default branch (origin/main,
	// origin/master, etc.). Branch-specific guidelines are intentionally
	// ignored to prevent prompt injection from untrusted PR authors.
	if defaultBranch, err := gitrepo.DefaultBranch(ctx, repoPath); err == nil {
		readReviewMD = func() string { return reviewMDFromRef(repoPath, defaultBranch) }
		cfg, err := config.LoadRepoConfigFromRef(repoPath, defaultBranch)
		if err != nil {
			if config.IsConfigParseError(err) {
				// A broken config suppresses every fallback, REVIEW.md
				// included: the operator's intent is unreadable, so guessing
				// at guidelines is worse than reviewing without them.
				log.Printf("prompt: invalid .roborev.toml on %s: %v",
					defaultBranch, err)
				return loadedGuidelines{}
			}
			log.Printf("prompt: failed to read .roborev.toml from %s: %v"+
				" (will try filesystem)", defaultBranch, err)
		} else if cfg != nil {
			return withReviewMD(loadedGuidelines{
				text:            cfg.ReviewGuidelines,
				configured:      strings.TrimSpace(cfg.ReviewGuidelines) != "" || !cfg.UsesReviewMDFallback(),
				supersedeGlobal: cfg.ReviewGuidelinesSupersedeGlobal,
			}, readReviewMD)
		}
	}

	// Fall back to filesystem config when default branch has no config
	// (e.g., no remote, or .roborev.toml not yet committed). Configured
	// review_guidelines still win over REVIEW.md here, including the
	// supersede flag that comes with them.
	var fs loadedGuidelines
	if fsCfg, err := config.LoadRepoConfig(repoPath); err == nil && fsCfg != nil {
		fs = loadedGuidelines{
			text:            fsCfg.ReviewGuidelines,
			configured:      strings.TrimSpace(fsCfg.ReviewGuidelines) != "" || !fsCfg.UsesReviewMDFallback(),
			supersedeGlobal: fsCfg.ReviewGuidelinesSupersedeGlobal,
		}
	}
	return withReviewMD(fs, readReviewMD)
}

func (b *Builder) previousAttemptContexts(gitRef string) ([]reviewAttemptContext, error) {
	if b.db == nil {
		return nil, nil
	}

	reviews, err := b.db.GetAllReviewsForGitRef(gitRef)
	if b.context().Err() != nil {
		return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
	}
	if err != nil || len(reviews) == 0 {
		return nil, nil
	}

	attempts := make([]reviewAttemptContext, 0, len(reviews))
	for _, review := range reviews {
		if b.kataReplies != nil {
			full, readErr := b.db.GetReviewByJobIDContext(b.context(), review.JobID)
			if readErr != nil && b.context().Err() != nil {
				return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
			}
			if readErr == nil {
				review = *full
				decorated, readErr := b.kataReplies.Decorate(b.context(), &review)
				if readErr != nil {
					return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, readErr)
				}
				review = *decorated
			}
		}
		attempt := reviewAttemptContext{Review: review}
		if review.JobID > 0 {
			responses, err := b.db.GetCommentsForJob(review.JobID)
			if err == nil {
				attempt.Responses = storage.PromptTrustedResponses(responses)
			}
		}
		attempts = append(attempts, attempt)
	}
	return attempts, nil
}

// getPreviousReviewContexts gets the N commits before the target and looks up their reviews and responses
func (b *Builder) getPreviousReviewContexts(sha string, count int) ([]HistoricalReviewContext, error) {
	// Get parent commits from git
	parentSHAs, err := git.GetParentCommitsCtx(b.context(), b.repoPath, sha, count)
	if err != nil {
		if b.context().Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
		}
		return nil, fmt.Errorf("get parent commits: %w", err)
	}
	return b.lookupReviewContexts(parentSHAs, false)
}

// lookupReviewContexts looks up reviews and responses for each SHA.
// When skipMissing is true, SHAs with no stored review are omitted from the
// result; otherwise a placeholder context (Review nil) is returned for them.
func (b *Builder) lookupReviewContexts(shas []string, skipMissing bool) ([]HistoricalReviewContext, error) {
	if b.db == nil {
		return nil, nil
	}
	var contexts []HistoricalReviewContext
	for _, sha := range shas {
		if b.context().Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
		}
		review, err := b.db.GetReviewByCommitSHA(sha)
		if err != nil {
			if b.context().Err() != nil {
				return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, b.context().Err())
			}
			if skipMissing {
				continue
			}
			contexts = append(contexts, HistoricalReviewContext{SHA: sha})
			continue
		}
		review, err = b.kataReplies.Decorate(b.context(), review)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrKataContextFatal, err)
		}
		ctx := HistoricalReviewContext{SHA: sha, Review: review}
		if review.JobID > 0 {
			if responses, err := b.db.GetCommentsForJob(review.JobID); err == nil {
				ctx.Responses = storage.PromptTrustedResponses(responses)
			}
		}
		contexts = append(contexts, ctx)
	}
	return contexts, nil
}

// BuildSimple constructs a simpler prompt without database context
func BuildSimple(repoPath, sha, agentName string) (string, error) {
	b := NewBuilder(nil).ForRepo(repoPath, 0)
	return b.Build(sha, 0, agentName, "", "")
}

const PreviousAttemptsHeader = `
## Previous Addressing Attempts

The following are previous attempts to address this or related reviews.
Learn from these to avoid repeating approaches that didn't fully resolve the issues.
Be pragmatic - if previous attempts were rejected for being too minor, make more substantive fixes.
If they were rejected for being over-engineered, keep it simpler.
`

const UserCommentsHeader = `## User Comments

The following comments were left by the developer on this or a related review.
Take them into account when applying fixes — they may flag false
positives, provide additional context, or request specific approaches.

`

func IsToolResponse(r storage.Response) bool {
	return strings.HasPrefix(r.Responder, "roborev-")
}

func SplitResponses(responses []storage.Response) (toolAttempts, userComments, plans []storage.Response) {
	for _, r := range storage.PromptTrustedResponses(responses) {
		if r.Responder == "roborev-plan" {
			plans = append(plans, r)
		} else if IsToolResponse(r) {
			toolAttempts = append(toolAttempts, r)
		} else {
			userComments = append(userComments, r)
		}
	}
	return toolAttempts, userComments, plans
}

func FormatToolAttempts(attempts []storage.Response) string {
	if len(attempts) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(PreviousAttemptsHeader)
	sb.WriteString("\n")
	for _, attempt := range attempts {
		fmt.Fprintf(&sb, "--- Attempt by %s at %s ---\n", attempt.Responder, attempt.CreatedAt.Format("2006-01-02 15:04"))
		sb.WriteString(attempt.Response)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

func FormatUserComments(comments []storage.Response) string {
	if len(comments) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(UserCommentsHeader)
	for _, c := range comments {
		fmt.Fprintf(&sb, "**%s** (%s):\n%s\n\n", c.Responder, c.CreatedAt.Format("2006-01-02 15:04"), c.Response)
	}
	return sb.String()
}

// BuildAddressPrompt constructs a prompt for addressing review findings.
// When minSeverity is non-empty, a severity filtering instruction is
// injected before the findings section.
func (b *Builder) BuildAddressPrompt(review *storage.Review, previousAttempts []storage.Response, minSeverity string) (string, error) {
	view := addressPromptView{
		SeverityFilter: config.SeverityInstruction(minSeverity),
		ReviewFindings: review.Output,
		JobID:          review.JobID,
	}

	view.ProjectGuidelines = buildProjectGuidelinesSectionView(
		LoadGuidelinesLocal(b.resolvedConfigRepoPath(), b.globalCfg),
	)

	if len(previousAttempts) > 0 {
		toolAttempts, userComments, plans := SplitResponses(previousAttempts)
		view.PreviousPlans = FormatPlans(plans)
		if len(toolAttempts) > 0 {
			view.ToolAttempts = make([]addressAttemptView, 0, len(toolAttempts))
			for _, attempt := range toolAttempts {
				when := ""
				if !attempt.CreatedAt.IsZero() {
					when = attempt.CreatedAt.Format("2006-01-02 15:04")
				}
				view.ToolAttempts = append(view.ToolAttempts, addressAttemptView{
					Responder: attempt.Responder,
					Response:  attempt.Response,
					When:      when,
				})
			}
		}
		if len(userComments) > 0 {
			view.UserComments = make([]addressAttemptView, 0, len(userComments))
			for _, comment := range userComments {
				when := ""
				if !comment.CreatedAt.IsZero() {
					when = comment.CreatedAt.Format("2006-01-02 15:04")
				}
				view.UserComments = append(view.UserComments, addressAttemptView{
					Responder: comment.Responder,
					Response:  comment.Response,
					When:      when,
				})
			}
		}
	}

	if review.Job != nil && review.Job.GitRef != "" && review.Job.GitRef != "dirty" {
		diff, err := git.GetDiff(b.repoPath, review.Job.GitRef)
		if err == nil && len(diff) > 0 && len(diff) < MaxPromptSize/2 {
			view.OriginalDiff = diff
			if !strings.HasSuffix(view.OriginalDiff, "\n") {
				view.OriginalDiff += "\n"
			}
		}
	}

	body, err := renderAddressPromptFromSections(view)
	if err != nil {
		return "", err
	}
	return GetSystemPrompt(review.Agent, "address") + "\n" + body, nil
}
