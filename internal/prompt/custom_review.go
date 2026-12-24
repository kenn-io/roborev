package prompt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"text/template"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
)

const structuredReviewOutputInstruction = `

Return exactly one JSON object, without a code fence or other text, with this shape:
{"schema_version":4,"summary":"...","verdict":"pass|fail|unable_to_review","findings":[{"severity":"critical|high|medium|low","kind":"defect|improvement","topic":null,"confidence":0.8,"unlikely":false,"nit":false,"problem":"...","fix":"...","file":"path/to/file.go","start_line":12,"end_line":14}]}
Use an empty findings array when there are no findings. This JSON format
replaces any Markdown output format specified earlier in the prompt. Return a
concise summary, your overall verdict, and every actionable finding. Do not say
in the summary whether the change passes or whether you found issues, even
where an earlier instruction asks for "No issues found."; the verdict and
findings say that.

Each finding needs:
- severity: critical, high, medium, or low.
- kind: "defect" when the code behaves wrongly in a case you can name;
  "improvement" when the code works but should still change, for example a
  missing or weak test, wrong documentation, or structure, duplication, or
  naming that will cost later work.
- topic: "tests", "documentation", "security", "performance", or "design" when
  the finding is about one of those areas, otherwise null. A defect can have a
  topic, such as a security hole; so can an improvement, such as a missing test.
- confidence: a number from 0 to 1 for how sure you are that the problem is
  real.
- unlikely: true only when nothing but a timing window or an input normal use
  doesn't produce reaches the problem; keep the severity the problem would otherwise have.
- nit: true only for a minor stylistic or naming suggestion that does not affect behavior or materially hinder maintenance. Use false when in doubt, regardless of severity.
- problem: for a defect, name the known input, state, or ordering that triggers
  it and the actual incorrect behavior, explaining the cause where known.
- fix: describe the correct observable behavior and any known legitimate
  behavior the change must preserve, as well as a suggested approach. For
  example, reject reads of another tenant's invoice while still allowing the
  caller to read their own invoices.
  For improvements, documentation, design, or custom rubrics, describe the
  concrete problem and desired outcome in the reviewed material; do not invent
  runtime behavior to fit this guidance.
  When known, include an observation or check that distinguishes wrong from
  correct behavior. Reproduction and regression-test guidance are optional.
  State uncertainty; distinguish source reasoning and proposed checks from
  checks actually run. Never invent an exploit, runnable test, or test result.
- file: the path relative to the repository root, or null when the finding has
  no single file.
- start_line and end_line: the first and last line of the problem in the file
  as it is after the change. Use the same number for a single line. Use null
  for both when the finding covers the whole file or has no file.

The verdict is "pass" when the change is acceptable, "fail" when it is not, and
"unable_to_review" only when you could not assess the change at all, for
example because the diff is missing or unreadable; explain why in the summary.`

// ReconcileStructuredOutputInstruction adds or removes the explicit JSON output
// contract. Native schema support is optional; every review must return JSON.
func ReconcileStructuredOutputInstruction(prompt string, structured bool) string {
	present := strings.Contains(prompt, structuredReviewOutputInstruction)
	switch {
	case structured && !present:
		return prompt + structuredReviewOutputInstruction
	case !structured && present:
		return strings.ReplaceAll(prompt, structuredReviewOutputInstruction, "")
	default:
		return prompt
	}
}

type customReviewTemplateData struct {
	ReviewType string
	Includes   map[string]string
}

// CheckCustomReviewTypes renders each effective template with its includes.
func CheckCustomReviewTypes(repoPath string, repoCfg *config.RepoConfig, globalCfg *config.Config, warnings io.Writer) error {
	b := NewBuilderWithConfig(nil, globalCfg).ForRepo(repoPath, 0)
	for _, name := range config.CustomReviewTypeNamesFromConfig(repoCfg, globalCfg) {
		resolved, _ := config.ResolveCustomReviewTypeFromConfig(name, repoCfg, globalCfg)
		if _, _, _, err := b.renderCustomReview(repoCfg, resolved, nil, warnings); err != nil {
			return err
		}
	}
	return nil
}

func (b *Builder) resolveSystemPromptWithRubric(
	agentName, reviewType, promptType string, result *BuildResult,
) (string, bool, []byte, error) {
	if config.IsBuiltInReviewType(reviewType) {
		return GetSystemPrompt(agentName, promptType), false, nil, nil
	}
	repoCfg, err := b.resolveRepoConfig()
	if err != nil {
		return "", false, nil, err
	}
	resolved, ok := config.ResolveCustomReviewTypeFromConfig(
		reviewType, repoCfg, b.globalCfg,
	)
	if !ok {
		return "", true, nil, fmt.Errorf(
			"custom review type %q is not configured", reviewType,
		)
	}
	return b.renderCustomReview(repoCfg, resolved, result, nil)
}

func (b *Builder) renderCustomReview(repoCfg *config.RepoConfig, resolved config.ResolvedReviewType, result *BuildResult, warnings io.Writer) (string, bool, []byte, error) {
	reviewType := resolved.Name
	archiveAllowed := config.ResolveKataRubricsMode(repoCfg, b.globalCfg) == config.KataModeCurrent
	skipped := false
	read := func(filePath string) (string, error) {
		trimmedPath := strings.TrimSpace(filePath)
		repoRelative := !isHomeRelativePath(trimmedPath) && !filepath.IsAbs(trimmedPath)
		// Global experiments also supply types through a repository overlay.
		if warnings != nil && repoRelative && b.resolvedConfigRepoPath() == "" {
			skipped = true
			return "", nil
		}
		checkContainment := archiveAllowed && (resolved.RepoDefined || repoRelative)
		data, inside, readErr := b.readCustomReviewFile(trimmedPath, checkContainment)
		if warnings != nil && repoRelative && !resolved.RepoDefined && errors.Is(readErr, os.ErrNotExist) {
			fmt.Fprintf(warnings, "Warning: review type %q from your global config can't run in this repository because its file %q is missing\n", reviewType, trimmedPath)
			skipped = true
			return "", nil
		}
		if checkContainment && !inside {
			if result != nil {
				result.RubricArchiveSkipReason = "rubric files resolved from the repository must remain inside the repository"
			}
			archiveAllowed = false
		}
		if readErr != nil {
			return "", readErr
		}
		return string(data), nil
	}

	templateText, err := read(resolved.Spec.Template)
	if err != nil {
		return "", true, nil, fmt.Errorf(
			"review type %q template: %w", reviewType, err,
		)
	}
	includes := make(map[string]string, len(resolved.Spec.Includes))
	for name, filePath := range resolved.Spec.Includes {
		contents, includeErr := read(filePath)
		if includeErr != nil {
			return "", true, nil, fmt.Errorf(
				"review type %q include %q: %w",
				reviewType, name, includeErr,
			)
		}
		includes[name] = contents
	}

	rendered, err := renderReviewTemplate(reviewType, templateText, includes, !skipped)
	if err != nil {
		return "", true, nil, err
	}
	if result != nil {
		result.RubricArchiveEnabled = archiveAllowed
	}
	trimmed := strings.TrimSpace(rendered)
	return trimmed + structuredReviewOutputInstruction, true, []byte(trimmed + "\n"), nil
}

// Go's built-in index ignores missingkey=error. Keep string indexing
// available both directly and after looking up an include.
func reviewTemplateIndex(value any, keys ...any) (any, error) {
	if value == nil {
		return nil, fmt.Errorf("index of untyped nil")
	}
	for _, key := range keys {
		switch v := value.(type) {
		case map[string]string:
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("include name must be a string")
			}
			value, ok = v[name]
			if !ok {
				return nil, fmt.Errorf("map has no entry for key %q", name)
			}
		case string:
			i := reflect.ValueOf(key)
			var offset uint64
			switch {
			case i.CanInt():
				offset = uint64(i.Int())
			case i.CanUint():
				offset = i.Uint()
			default:
				return nil, fmt.Errorf("string index must be an integer")
			}
			if offset >= uint64(len(v)) {
				return nil, fmt.Errorf("string index out of range: %v", key)
			}
			value = v[offset]
		default:
			return nil, fmt.Errorf("cannot index %T", value)
		}
	}
	return value, nil
}

// renderReviewTemplate parses the template and, if execute is set, renders it.
// Validation can't execute one whose files are out of scope.
func renderReviewTemplate(reviewType, text string, includes map[string]string, execute bool) (string, error) {
	tmpl, err := template.New(reviewType).
		Option("missingkey=error").
		Funcs(template.FuncMap{"index": reviewTemplateIndex}).
		Parse(text)
	if err != nil {
		return "", fmt.Errorf(
			"review type %q parse template: %w", reviewType, err,
		)
	}
	if !execute {
		return "", nil
	}
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, customReviewTemplateData{
		ReviewType: reviewType,
		Includes:   includes,
	}); err != nil {
		return "", fmt.Errorf(
			"review type %q render template: %w", reviewType, err,
		)
	}
	return rendered.String(), nil
}

func (b *Builder) resolveRepoConfig() (*config.RepoConfig, error) {
	if b.repoCfgSet {
		return b.repoCfg, nil
	}
	if b.repoCfgRef != "" {
		return config.LoadRepoConfigFromRef(b.resolvedConfigRepoPath(), b.repoCfgRef)
	}
	return config.LoadRepoConfig(b.resolvedConfigRepoPath())
}

// ReviewContextCount returns how many earlier reviews to include as context,
// resolved against the same repo config the builder uses for everything else.
func (b *Builder) ReviewContextCount() (int, error) {
	repoCfg, err := b.resolveRepoConfig()
	if err != nil {
		return 0, err
	}
	return config.ResolveReviewContextCount(repoCfg, b.globalCfg), nil
}

func isHomeRelativePath(filePath string) bool {
	return filePath == "~" || strings.HasPrefix(filePath, "~/") || strings.HasPrefix(filePath, `~\`)
}

func (b *Builder) readCustomReviewFile(
	filePath string, checkContainment bool,
) ([]byte, bool, error) {
	filePath = strings.TrimSpace(filePath)
	resolvedPath := filePath
	if isHomeRelativePath(filePath) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, false, err
		}
		resolvedPath = filepath.Join(home, strings.TrimLeft(filePath[1:], `/\`))
	} else if !filepath.IsAbs(filePath) && b.repoCfgRef != "" {
		clean := path.Clean(filepath.ToSlash(filePath))
		if clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") {
			data, err := b.readCustomReviewRefFile(clean)
			return data, false, err
		}
		resolvedPath = filepath.Join(b.resolvedConfigRepoPath(), filePath)
	} else if !filepath.IsAbs(filePath) {
		resolvedPath = filepath.Join(b.resolvedConfigRepoPath(), filePath)
	}
	if !checkContainment {
		data, err := os.ReadFile(resolvedPath)
		return data, false, err
	}
	root, rootErr := filepath.EvalSymlinks(b.resolvedConfigRepoPath())
	if rootErr == nil {
		root, rootErr = filepath.Abs(root)
	}
	var repoRoot *os.Root
	if rootErr == nil {
		repoRoot, rootErr = os.OpenRoot(root)
		if rootErr == nil {
			defer repoRoot.Close()
		}
	}
	// Read the canonical path used for the containment decision, so a later
	// change to the configured symlink cannot change the file we read.
	canonical, canonErr := filepath.EvalSymlinks(resolvedPath)
	if canonErr == nil {
		canonical, canonErr = filepath.Abs(canonical)
	}
	if rootErr == nil && canonErr == nil {
		rel, relErr := filepath.Rel(root, canonical)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			// Root confines the actual open even if a directory is replaced after
			// the containment check. External sources remain renderable below.
			data, readErr := repoRoot.ReadFile(rel)
			return data, true, readErr
		}
		data, err := os.ReadFile(canonical)
		return data, false, err
	}
	data, err := os.ReadFile(resolvedPath)
	return data, false, err
}

func (b *Builder) readCustomReviewRefFile(
	filePath string,
) ([]byte, error) {
	seen := make(map[string]struct{})
	for {
		if _, ok := seen[filePath]; ok {
			return nil, fmt.Errorf("custom review file symlink cycle at %q", filePath)
		}
		seen[filePath] = struct{}{}

		parts := strings.Split(filePath, "/")
		var entry git.RefFile
		var linkPath string
		var remaining string
		for i := range parts {
			candidate := path.Join(parts[:i+1]...)
			candidateEntry, err := git.ReadRefFile(
				b.repoPath, b.repoCfgRef, candidate,
			)
			if err != nil {
				if i == len(parts)-1 {
					return nil, err
				}
				continue
			}
			if !candidateEntry.Symlink {
				if i != len(parts)-1 {
					return nil, fmt.Errorf(
						"git path %s:%s is not a directory",
						b.repoCfgRef, candidate,
					)
				}
				return candidateEntry.Data, nil
			}
			entry = candidateEntry
			linkPath = candidate
			remaining = path.Join(parts[i+1:]...)
			break
		}

		linkTarget := string(entry.Data)
		if path.IsAbs(filepath.ToSlash(linkTarget)) || filepath.IsAbs(linkTarget) {
			return os.ReadFile(filepath.Join(linkTarget, filepath.FromSlash(remaining)))
		}
		filesystemTarget := filepath.Clean(filepath.Join(
			b.resolvedConfigRepoPath(),
			filepath.FromSlash(path.Dir(linkPath)),
			linkTarget,
			filepath.FromSlash(remaining),
		))
		relativeTarget, relErr := filepath.Rel(b.resolvedConfigRepoPath(), filesystemTarget)
		if relErr != nil || relativeTarget == ".." ||
			strings.HasPrefix(relativeTarget, ".."+string(filepath.Separator)) {
			return os.ReadFile(filesystemTarget)
		}
		filePath = filepath.ToSlash(relativeTarget)
	}
}
