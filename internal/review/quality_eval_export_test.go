//go:build qualityeval

package review

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func qualityExportCommitted(ctx context.Context, product, productHead, harness, harnessHead, destination string) error {
	for _, item := range []struct{ root, head string }{{product, productHead}, {harness, harnessHead}} {
		resolved, err := qualityCommand(ctx, item.root, "git", "--no-replace-objects", "rev-parse", "--verify", item.head+"^{commit}")
		if err != nil || resolved != item.head {
			return fmt.Errorf("invalid committed revision %q", item.head)
		}
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	if err := qualityExportProduct(ctx, product, productHead, destination); err != nil {
		return err
	}
	review := filepath.Join(destination, "internal", "review")
	old, err := filepath.Glob(filepath.Join(review, "quality_eval*_test.go"))
	if err != nil {
		return err
	}
	for _, path := range old {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(review, "testdata", "quality")); err != nil {
		return err
	}
	listed, err := qualityCommand(ctx, harness, "git", "--no-replace-objects", "ls-tree", "-r", "--name-only", harnessHead, "--", "internal/review")
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(listed, "\n") {
		if (!strings.HasPrefix(name, "internal/review/quality_eval") || !strings.HasSuffix(name, "_test.go") || strings.Contains(strings.TrimPrefix(name, "internal/review/"), "/")) && !strings.HasPrefix(name, "internal/review/testdata/quality/") {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "show", harnessHead+":"+name)
		cmd.Dir = harness
		cmd.Env = qualityOfflineEnv(os.Environ())
		data, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("read harness blob %s: %w", name, err)
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func qualityExportProduct(ctx context.Context, product, head, destination string) error {
	empty, err := qualityCommand(ctx, product, "git", "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return err
	}
	// Apply a patch outside the repository so checkout filters never rewrite committed bytes.
	diff := exec.CommandContext(ctx, "git", "--no-replace-objects", "diff-tree", "-r", "-p", "--binary",
		"--no-ext-diff", "--no-textconv", "--no-renames", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/", "--no-color", empty, head)
	diff.Dir = product
	diff.Env = qualityOfflineEnv(os.Environ())
	patch, err := diff.Output()
	if err != nil {
		return fmt.Errorf("diff committed product: %w", err)
	}
	apply := exec.CommandContext(ctx, "git", "apply", "--allow-empty", "--whitespace=nowarn")
	apply.Dir = destination
	apply.Env = append(diff.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(destination))
	apply.Stdin = bytes.NewReader(patch)
	if out, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("export committed product: %w: %s", err, out)
	}
	return nil
}

func TestQualityExportUsesCommittedProductAndSelectedHarness(t *testing.T) {
	product := testutil.NewTestRepo(t)
	productHead := product.CommitFiles(map[string]string{"product.txt": "committed", "internal/review/quality_eval_old_test.go": "obsolete", "internal/review/testdata/quality/stale.json": "x"}, "product")
	harness := testutil.NewTestRepo(t)
	files := map[string]string{"internal/review/quality_eval_new_test.go": "selected harness"}
	for _, name := range qualityCorpusPaths() {
		data, err := os.ReadFile(filepath.Join(qualityDataRoot(), filepath.FromSlash(name)))
		require.NoError(t, err)
		files["internal/review/testdata/quality/"+name] = string(data)
	}
	harnessHead := harness.CommitFiles(files, "harness")
	product.WriteFile("product.txt", "dirty")
	product.WriteFile("untracked.txt", "untracked")
	destination := filepath.Join(t.TempDir(), "src")
	require.NoError(t, qualityExportCommitted(t.Context(), product.Root, productHead, harness.Root, harnessHead, destination))
	product.WriteFile("product.txt", "mutated after export")
	data, err := os.ReadFile(filepath.Join(destination, "product.txt"))
	require.NoError(t, err)
	assert.Equal(t, "committed", string(data))
	data, err = os.ReadFile(filepath.Join(destination, "internal/review/quality_eval_new_test.go"))
	require.NoError(t, err)
	assert.Equal(t, "selected harness", string(data))
	for _, name := range qualityCorpusPaths() {
		want, err := os.ReadFile(filepath.Join(qualityDataRoot(), filepath.FromSlash(name)))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(destination, "internal/review/testdata/quality", filepath.FromSlash(name)))
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	assert.NoFileExists(t, filepath.Join(destination, "untracked.txt"))
	assert.NoFileExists(t, filepath.Join(destination, "internal/review/quality_eval_old_test.go"))
	assert.NoFileExists(t, filepath.Join(destination, "internal/review/testdata/quality/stale.json"))
	assert.Error(t, qualityExportCommitted(t.Context(), product.Root, "HEAD", harness.Root, harnessHead, filepath.Join(t.TempDir(), "invalid")))
}

func TestQualityExportIgnoresCheckoutConversions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix smudge filter and executable mode")
	}
	product := testutil.NewTestRepo(t)
	product.CommitFiles(map[string]string{
		".gitattributes": "crlf.txt text eol=crlf\nupper.txt filter=upper\n",
		"crlf.txt":       "a\nb\n",
		"upper.txt":      "committed\n",
		"run.sh":         "#!/bin/sh\n",
	}, "product")
	product.RunGit("update-index", "--chmod=+x", "run.sh")
	product.RunGit("commit", "-m", "mark script executable")
	head := product.HeadSHA()
	product.Config("filter.upper.smudge", "tr a-z A-Z")
	destination := filepath.Join(product.Root, "src")
	require.NoError(t, qualityExportCommitted(t.Context(), product.Root, head, product.Root, head, destination))
	for name, want := range map[string]string{"crlf.txt": "a\nb\n", "upper.txt": "committed\n"} {
		got, err := os.ReadFile(filepath.Join(destination, name))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), name)
	}
	info, err := os.Stat(filepath.Join(destination, "run.sh"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode().Perm()&0o111)
}

func TestQualityBuildUsesExportAndFrozenHeads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a synthetic Unix executable")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "invocation")
	script := "#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$GOTOOLCHAIN\" \"$GOPROXY\" \"$GOSUMDB\" \"${CODEX_HOME-unset}\" \"$@\" > \"$QUALITY_FAKE_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QUALITY_FAKE_LOG", log)
	t.Setenv("CODEX_HOME", "synthetic-override")
	export := filepath.Join(dir, "src")
	require.NoError(t, os.Mkdir(export, 0o700))
	require.NoError(t, qualityBuildEvaluationBinary(t.Context(), export, "product-head", "harness-head", filepath.Join(dir, "binary")))
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.GreaterOrEqual(t, len(lines), 6)
	resolved, err := filepath.EvalSymlinks(export)
	require.NoError(t, err)
	assert.Equal(t, resolved, lines[0])
	assert.Equal(t, []string{"local", "off", "off", "unset"}, lines[1:5])
	assert.Contains(t, lines, "-tags=qualityeval")
	assert.Contains(t, lines, "-trimpath")
	assert.Contains(t, string(data), "qualityBuiltProductHead=product-head")
	assert.Contains(t, string(data), "qualityBuiltHarnessHead=harness-head")
}

func TestQualityBuildIgnoresSavedGoFlags(t *testing.T) {
	root := t.TempDir()
	export := filepath.Join(root, "src")
	override := filepath.Join(root, "override")
	for _, dir := range []string{filepath.Join(export, "dep"), filepath.Join(export, "internal", "review"), override} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	files := map[string]string{
		filepath.Join(export, "go.mod"):                              "module go.kenn.io/roborev\n\ngo 1.27.3\n\nrequire example.test/dep v0.0.0\nreplace example.test/dep => ./dep\n",
		filepath.Join(export, "dep", "go.mod"):                       "module example.test/dep\n\ngo 1.27.3\n",
		filepath.Join(export, "dep", "dep.go"):                       "package dep\nconst Value = \"committed\"\n",
		filepath.Join(override, "go.mod"):                            "module example.test/dep\n\ngo 1.27.3\n",
		filepath.Join(override, "dep.go"):                            "package dep\nconst Value = \"override\"\n",
		filepath.Join(export, "internal", "review", "probe_test.go"): "package review\nimport (\"fmt\"; \"testing\"; \"example.test/dep\")\nvar qualityBuiltProductHead, qualityBuiltHarnessHead string\nfunc TestProbe(t *testing.T) { fmt.Printf(\"dep=%s product=%s harness=%s\\n\", dep.Value, qualityBuiltProductHead, qualityBuiltHarnessHead) }\n",
		filepath.Join(root, "alt.mod"):                               "module go.kenn.io/roborev\n\ngo 1.27.3\n\nrequire example.test/dep v0.0.0\nreplace example.test/dep => " + override + "\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(name, []byte(content), 0o600))
	}
	cache := filepath.Join(root, "cache")
	goenv := filepath.Join(root, "goenv")
	require.NoError(t, os.WriteFile(goenv, []byte("GOFLAGS=-modfile="+filepath.Join(root, "alt.mod")+"\nGOCACHE="+cache+"\n"), 0o600))
	t.Setenv("GOENV", goenv)
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOCACHE", "")
	bin := filepath.Join(root, "probe")
	require.NoError(t, qualityBuildEvaluationBinary(t.Context(), export, "product-head", "harness-head", bin))
	output, err := exec.CommandContext(t.Context(), bin, "-test.run=^TestProbe$", "-test.v").CombinedOutput()
	require.NoError(t, err, "%s", output)
	assert.Contains(t, string(output), "dep=committed product=product-head harness=harness-head")
	entries, err := os.ReadDir(cache)
	require.NoError(t, err)
	assert.NotEmpty(t, entries)
}
