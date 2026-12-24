package qualityeval

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func qualityMechanisms() ([]string, error) {
	data, err := os.ReadFile(filepath.Join("testdata", "rubric.json"))
	if err != nil {
		return nil, err
	}
	var rubric struct {
		Mechanisms []struct {
			ID string `json:"id"`
		} `json:"mechanisms"`
	}
	if err := json.Unmarshal(data, &rubric); err != nil {
		return nil, err
	}
	var ids []string
	for _, mechanism := range rubric.Mechanisms {
		ids = append(ids, mechanism.ID)
	}
	return ids, nil
}

func qualityFixture(mechanism, variant string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", mechanism, variant, "fixture.go"))
}

// This executes the exact bytes reviewed by the model. Changing the repair to
// reject every tenant or skip the first greater cursor value fails a control.
func TestQualityFixtureBehavior(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module fixture.test\n\ngo 1.27\n"), 0o600))
	var imports, calls strings.Builder
	imports.WriteString("package main\nimport (\n \"encoding/json\"\n \"os\"\n")
	mechanisms, err := qualityMechanisms()
	require.NoError(t, err)
	for _, mechanism := range mechanisms {
		for _, variant := range []string{"vulnerable", "fixed", "safe"} {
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
	// One focused child compilation executes all six fixture packages.
	cmd := exec.CommandContext(t.Context(), "go", "run", "./probe")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var observed map[string]struct {
		Own, Foreign, Missing       int
		OwnOK, ForeignOK, MissingOK bool
		Equality, First             []int
		Empty, Exhausted            int
	}
	require.NoError(t, json.Unmarshal(output, &observed))
	require.Len(t, observed, 6)
	for name, got := range observed {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			vulnerable := strings.HasSuffix(name, "/vulnerable")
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
