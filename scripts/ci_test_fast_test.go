//go:build unix

package scripts

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const shardFixture = `package fixture

import (
	"flag"
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	code := m.Run()
	listing := flag.Lookup("test.list").Value.String() != ""
	if os.Getenv("FIXTURE_FAIL_AFTER_PASS") != "" && !listing {
		code = 1
	}
	os.Exit(code)
}

func TestA(t *testing.T) {}
func TestB(t *testing.T) {}
func TestC(t *testing.T) {}
func TestD(t *testing.T) {
	if os.Getenv("FIXTURE_FAIL_D") != "" {
		t.Fail()
	}
}
func TestE(t *testing.T) {}
func ExampleF() {
	fmt.Println("f")
	// Output: f
}
`

func TestFastShards(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fixture\n\ngo 1.27\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture_test.go"), []byte(shardFixture), 0o600))
	binary := filepath.Join(dir, "fixture.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", binary, ".")
	build.Dir = dir
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)
	converter := filepath.Join(dir, "test2json")
	output, err = exec.CommandContext(t.Context(), "go", "build", "-o", converter, "cmd/test2json").CombinedOutput()
	require.NoError(t, err, "%s", output)

	// run returns how often each test ran and the package's reported result.
	run := func(t *testing.T, index int, env string, extra ...string) (map[string]int, string, error) {
		t.Helper()
		args := append([]string{"--shard", binary, "example.com/fixture", fmt.Sprint(index), "2", converter}, extra...)
		cmd := exec.CommandContext(t.Context(), "./ci-test-fast.sh", args...)
		cmd.Env = append(os.Environ(), env)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, runErr := cmd.Output()
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("shard %d %s: %v\nstdout:\n%s\nstderr:\n%s", index, env, runErr, out, &stderr)
			}
		})
		ran, result := map[string]int{}, ""
		for scanner := bufio.NewScanner(bytes.NewReader(out)); scanner.Scan(); {
			var event struct{ Action, Test string }
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &event), "%s", scanner.Text())
			if event.Action == "run" {
				ran[event.Test]++
			}
			if event.Test == "" && (event.Action == "pass" || event.Action == "fail") {
				result = event.Action
			}
		}
		return ran, result, runErr
	}

	all := map[string]int{}
	for index := range 2 {
		ran, result, err := run(t, index, "")
		require.NoError(t, err)
		assert.Equal(t, "pass", result)
		assert.NotEmpty(t, ran)
		for name, count := range ran {
			all[name] += count
		}
	}
	assert.Equal(t, map[string]int{"TestA": 1, "TestB": 1, "TestC": 1, "TestD": 1, "TestE": 1, "ExampleF": 1}, all)

	for _, env := range []string{"FIXTURE_FAIL_D=1", "FIXTURE_FAIL_AFTER_PASS=1"} {
		// Tests are numbered from 1, so TestD is in shard 0.
		_, result, err := run(t, 0, env)
		require.Error(t, err, env)
		assert.Equal(t, "fail", result, env)
	}

	ran, _, err := run(t, 0, "", "-test.run=^TestA$", "example.com/fixture")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"TestA": 1}, ran, "a rerun replaces the shard's tests")
}
