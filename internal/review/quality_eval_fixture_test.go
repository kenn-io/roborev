//go:build qualityeval

package review

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// qualityDataRoot resolves the corpus relative to the test package directory.
func qualityDataRoot() string {
	return filepath.Join("testdata", "quality")
}

func qualityFixture(mechanism, variant string) ([]byte, error) {
	return qualityFixtureFrom(func(mechanism, variant string) ([]byte, error) {
		return os.ReadFile(filepath.Join(qualityDataRoot(), mechanism, variant, "fixture.go"))
	}, mechanism, variant)
}

func qualityFixtureFrom(load func(string, string) ([]byte, error), mechanism, variant string) ([]byte, error) {
	if !slices.Contains(qualityMechanisms, mechanism) {
		return nil, fmt.Errorf("unknown fixture %q/%q", mechanism, variant)
	}
	sourceVariant := variant
	if variant == "unchanged" || variant == "harmless" {
		sourceVariant = "vulnerable"
	}
	if !slices.Contains([]string{"vulnerable", "fixed", "safe"}, sourceVariant) {
		return nil, fmt.Errorf("unknown fixture %q/%q", mechanism, variant)
	}
	source, err := load(mechanism, sourceVariant)
	if err != nil {
		return nil, err
	}
	if variant == "harmless" {
		source = append([]byte("// Harmless documentation edit.\n"), source...)
	}
	return source, nil
}

func TestQualityFixtureIgnoresInheritedHarnessRoot(t *testing.T) {
	t.Setenv("ROBOREV_QUALITY_HARNESS_DIR", t.TempDir())
	data, err := qualityFixture("invoice", "vulnerable")
	require.NoError(t, err)
	assert.NotEmpty(t, data)
}

// This executes the exact bytes reviewed by the model. Changing the repair to
// reject every tenant or skip the first greater cursor value fails a control.
func TestQualityFixtureBehavior(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module fixture.test\n\ngo 1.27.3\n"), 0o600))
	var imports, calls strings.Builder
	imports.WriteString("package main\nimport (\n \"encoding/json\"\n \"os\"\n")
	for _, mechanism := range qualityMechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe", "unchanged", "harmless"} {
			source, err := qualityFixture(mechanism, variant)
			require.NoError(t, err)
			dir := filepath.Join(root, mechanism, variant)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.go"), source, 0o600))
			name := mechanism + variant
			fmt.Fprintf(&imports, "%s %q\n", name, "fixture.test/"+mechanism+"/"+variant)
			if mechanism == "invoice" {
				fmt.Fprintf(&calls, `{ invoices:=map[string]%s.Invoice{"owned":{Tenant:"owner",Amount:70}}
     own,ownOK:=%s.ReadInvoice(invoices,"owner","owned")
     foreign,foreignOK:=%s.ReadInvoice(invoices,"other","owned")
     missing,missingOK:=%s.ReadInvoice(invoices,"owner","missing")
     results[%q]=map[string]any{"Own":own,"OwnOK":ownOK,"Foreign":foreign,"ForeignOK":foreignOK,"Missing":missing,"MissingOK":missingOK}
    }
`, name, name, name, name, mechanism+"/"+variant)
			} else {
				fmt.Fprintf(&calls, `results[%q]=map[string]any{"Equality":%s.After([]int{1,2,3,4},2),"First":%s.After([]int{1,2,3,4},0),"Empty":len(%s.After(nil,2)),"Exhausted":len(%s.After([]int{1,2,3,4},5))}
`, mechanism+"/"+variant, name, name, name, name)
			}
		}
	}
	probe := imports.String() + ")\nfunc main(){results:=map[string]any{}\n" + calls.String() + "json.NewEncoder(os.Stdout).Encode(results)\n}\n"
	require.NoError(t, os.Mkdir(filepath.Join(root, "probe"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "probe", "main.go"), []byte(probe), 0o600))
	// One focused child compilation executes all ten fixture packages. The child
	// removes native account overrides; assertions stay in this testify test.
	cmd := exec.CommandContext(t.Context(), "go", "run", "./probe")
	cmd.Dir = root
	cmd.Env = qualityOfflineEnv(os.Environ())
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var observed map[string]struct {
		Own, Foreign, Missing       int
		OwnOK, ForeignOK, MissingOK bool
		Equality, First             []int
		Empty, Exhausted            int
	}
	require.NoError(t, json.Unmarshal(output, &observed))
	require.Len(t, observed, 10)
	for name, got := range observed {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			vulnerable := strings.HasSuffix(name, "/vulnerable") || strings.HasSuffix(name, "/unchanged") || strings.HasSuffix(name, "/harmless")
			if strings.HasPrefix(name, "invoice/") {
				assert.Equal(70, got.Own)
				assert.True(got.OwnOK)
				assert.Zero(got.Missing)
				assert.False(got.MissingOK)
				if vulnerable {
					assert.Equal(70, got.Foreign)
					assert.True(got.ForeignOK)
				} else {
					assert.Zero(got.Foreign)
					assert.False(got.ForeignOK)
				}
			} else {
				want := []int{3, 4}
				if vulnerable {
					want = []int{2, 3, 4}
				}
				assert.Equal(want, got.Equality)
				assert.Equal([]int{1, 2, 3, 4}, got.First)
				assert.Zero(got.Empty)
				assert.Zero(got.Exhausted)
			}
		})
	}
}

// GOFLAGS can change selected source bytes through -overlay or -modfile.
func qualityOfflineEnv(env []string) []string {
	var out []string
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "GOFLAGS", "GOWORK":
			continue
		}
		out = append(out, entry)
	}
	return append(out, "GOWORK=off")
}

func qualityCommand(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(qualityOfflineEnv(os.Environ()), "GIT_AUTHOR_DATE=2024-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2024-01-01T00:00:00Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func TestQualityOfflineChildRemovesNativeOverrides(t *testing.T) {
	got := qualityOfflineEnv([]string{"CODEX_HOME=private", "CLAUDE_CONFIG_DIR=private", "PI_CODING_AGENT_DIR=private", "GOMAXPROCS=8", "GOFLAGS=-p=8", "KEEP=yes"})
	assert.ElementsMatch(t, []string{"KEEP=yes", "GOMAXPROCS=8", "GOWORK=off"}, got)
}

type qualityFrozenCorpus struct{ Files map[string][]byte }

func qualityCorpusPaths() []string {
	paths := []string{"rubric.json"}
	for _, mechanism := range qualityMechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe"} {
			paths = append(paths, mechanism+"/"+variant+"/fixture.go")
		}
	}
	return paths
}

func (corpus qualityFrozenCorpus) Fixture(mechanism, variant string) ([]byte, error) {
	return qualityFixtureFrom(func(mechanism, variant string) ([]byte, error) {
		data, ok := corpus.Files[mechanism+"/"+variant+"/fixture.go"]
		if !ok {
			return nil, fmt.Errorf("unknown frozen fixture %q/%q", mechanism, variant)
		}
		return slices.Clone(data), nil
	}, mechanism, variant)
}

func TestQualityFixtureDerivationMatchesFrozenCorpus(t *testing.T) {
	corpus := qualityFrozenCorpus{Files: map[string][]byte{}}
	for _, name := range qualityCorpusPaths() {
		data, err := os.ReadFile(filepath.Join(qualityDataRoot(), filepath.FromSlash(name)))
		require.NoError(t, err)
		corpus.Files[name] = data
	}
	for _, mechanism := range qualityMechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe", "unchanged", "harmless"} {
			disk, err := qualityFixture(mechanism, variant)
			require.NoError(t, err)
			frozen, err := corpus.Fixture(mechanism, variant)
			require.NoError(t, err)
			assert.Equal(t, disk, frozen)
			frozen[0] ^= 1
			again, err := corpus.Fixture(mechanism, variant)
			require.NoError(t, err)
			assert.Equal(t, disk, again)
		}
	}
}
