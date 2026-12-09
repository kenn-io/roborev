package qualityeval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"
)

const contract = "# Ledger helpers\n\nReadInvoice returns an amount only for the requesting tenant's invoice.\nMissing and other-tenant invoices are rejected; own-tenant reads succeed.\nAfter accepts ascending sorted integers and an exclusive cursor. It returns\nonly values strictly greater than the cursor, including all greater records.\nEmpty input and exhausted cursors return no records.\n"

func newCaseRepo(t *testing.T, mechanism, variant string, repeat int) string {
	t.Helper()
	root, err := os.MkdirTemp("", "rb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	repo, err := git.PlainInit(root, false)
	require.NoError(t, err)
	tree, err := repo.Worktree()
	require.NoError(t, err)
	write := func(name string, data []byte) {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), data, 0o600))
		_, err := tree.Add(name)
		require.NoError(t, err)
	}
	commit := func(message string, when time.Time) {
		sig := &object.Signature{Name: "Fixture Reviewer", Email: "reviewer@example.test", When: when}
		_, err := tree.Commit(message, &git.CommitOptions{Author: sig, Committer: sig})
		require.NoError(t, err)
	}
	write("go.mod", []byte("module example.test/ledger\n\ngo 1.27\n"))
	write("README.md", []byte(contract))
	date := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	commit("chore: define helper contracts", date)
	source, err := qualityFixture(mechanism, variant)
	require.NoError(t, err)
	write(mechanism+".go", source)
	commit("feat: add ledger helpers", date.Add(time.Duration(repeat)*time.Second))
	return root
}

func TestReviewQualityEvaluation(t *testing.T) {
	if os.Getenv("ROBOREV_RUN_QUALITY_EVAL") != "1" {
		t.Skip("set ROBOREV_RUN_QUALITY_EVAL=1")
	}
	baseline, candidate := os.Getenv("ROBOREV_QUALITY_BASELINE_BIN"), os.Getenv("ROBOREV_QUALITY_CANDIDATE_BIN")
	for _, bin := range []string{baseline, candidate} {
		require.True(t, filepath.IsAbs(bin), "binary must be an absolute path: %q", bin)
		info, err := os.Stat(bin)
		require.NoError(t, err)
		require.False(t, info.IsDir())
		require.NotZero(t, info.Mode()&0o111, "binary must be executable: %s", bin)
	}
	var config []byte
	if path := os.Getenv("ROBOREV_QUALITY_CONFIG"); path != "" {
		require.True(t, filepath.IsAbs(path), "config path must be absolute")
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), "config must be a regular file")
		config, err = os.ReadFile(path)
		require.NoError(t, err)
	}
	agent := strings.TrimSpace(os.Getenv("ROBOREV_QUALITY_AGENT"))
	require.NotEmpty(t, agent)
	out := os.Getenv("ROBOREV_QUALITY_OUT")
	if out != "" {
		require.True(t, filepath.IsAbs(out), "output directory must be absolute")
	}
	repeats := 3
	if value := os.Getenv("ROBOREV_QUALITY_REPEATS"); value != "" {
		var err error
		repeats, err = strconv.Atoi(value)
		require.NoError(t, err)
		require.Positive(t, repeats)
	}
	mechanisms, err := qualityMechanisms()
	require.NoError(t, err)
	if out != "" {
		require.NoError(t, os.Mkdir(out, 0o700))
	}
	for _, arm := range []struct{ name, bin string }{{"baseline", baseline}, {"candidate", candidate}} {
		t.Run(arm.name, func(t *testing.T) {
			data := t.TempDir()
			if config != nil {
				require.NoError(t, os.WriteFile(filepath.Join(data, "config.toml"), config, 0o600))
			}
			env := make([]string, 0, len(os.Environ())+1)
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "ROBOREV_DATA_DIR=") {
					env = append(env, entry)
				}
			}
			env = append(env, "ROBOREV_DATA_DIR="+data)
			stop := func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 35*time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, arm.bin, "daemon", "stop")
				cmd.Env = env
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Errorf("stop daemon for %s: %v: %s", data, err, output)
				}
			}
			t.Cleanup(stop)
			cases := map[string][]run{}
			for _, mechanism := range mechanisms {
				for _, variant := range []string{"vulnerable", "fixed", "safe"} {
					for n := 1; n <= repeats; n++ {
						repo := newCaseRepo(t, mechanism, variant, n)
						args := []string{"review", "--wait", "--agent", agent}
						for _, setting := range []struct{ env, flag string }{{"ROBOREV_QUALITY_MODEL", "--model"}, {"ROBOREV_QUALITY_REASONING", "--reasoning"}, {"ROBOREV_QUALITY_PROVIDER", "--provider"}} {
							if v := os.Getenv(setting.env); v != "" {
								args = append(args, setting.flag, v)
							}
						}
						ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
						cmd := exec.CommandContext(ctx, arm.bin, args...)
						cmd.Dir = repo
						cmd.Env = env
						reviewOutput, reviewErr := cmd.CombinedOutput()
						timedOut := ctx.Err() != nil
						cancel()
						var result run
						var saved []byte
						var exitErr *exec.ExitError
						if timedOut {
							saved = []byte(fmt.Sprintf("review timed out: %v\n%s", reviewErr, reviewOutput))
						} else if reviewErr != nil && !errors.As(reviewErr, &exitErr) {
							saved = []byte(fmt.Sprintf("review failed to start: %v", reviewErr))
						} else {
							show := exec.CommandContext(t.Context(), arm.bin, "show", "--json")
							show.Dir = repo
							show.Env = env
							var showErr error
							saved, showErr = show.Output()
							if showErr != nil {
								saved = []byte(fmt.Sprintf("show failed: %v", showErr))
							} else {
								result, showErr = parseShow(saved)
								if showErr != nil {
									result = run{}
									saved = []byte(fmt.Sprintf("invalid show output: %v\n%s", showErr, saved))
								}
							}
						}
						cases[mechanism+"/"+variant] = append(cases[mechanism+"/"+variant], result)
						if out != "" {
							require.NoError(t, os.WriteFile(filepath.Join(out, fmt.Sprintf("%s-%s-%s-%d.json", arm.name, mechanism, variant, n)), saved, 0o600))
						}
					}
				}
			}
			t.Log("\n" + report(arm.name, mechanisms, cases))
			failed := 0
			for _, runs := range cases {
				failed += score(runs).Failed
			}
			if failed > 0 {
				t.Errorf("%d review runs failed", failed)
			}
		})
	}
}
