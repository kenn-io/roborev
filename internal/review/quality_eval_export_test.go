//go:build qualityeval

package review

import (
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
		resolved, err := qualityCommand(ctx, item.root, "git", "rev-parse", "--verify", item.head+"^{commit}")
		if err != nil || resolved != item.head {
			return fmt.Errorf("invalid committed revision %q", item.head)
		}
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	indexDir, err := os.MkdirTemp(filepath.Dir(destination), "quality-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(indexDir)
	indexName := filepath.Join(indexDir, "index")
	for _, args := range [][]string{{"read-tree", productHead}, {"checkout-index", "-a", "--prefix=" + destination + string(os.PathSeparator)}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = product
		cmd.Env = append(qualityOfflineEnv(os.Environ()), "GIT_INDEX_FILE="+indexName)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("export product: %w: %s", err, out)
		}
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
	listed, err := qualityCommand(ctx, harness, "git", "ls-tree", "-r", "--name-only", harnessHead, "--", "internal/review")
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(listed, "\n") {
		if (!strings.HasPrefix(name, "internal/review/quality_eval") || !strings.HasSuffix(name, "_test.go") || strings.Contains(strings.TrimPrefix(name, "internal/review/"), "/")) && !strings.HasPrefix(name, "internal/review/testdata/quality/") {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "show", harnessHead+":"+name)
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
