package kata

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stubArchiveHelp(c *CLIClient, help string) {
	run := c.run
	c.run = func(ctx context.Context, c *CLIClient, args []string, stdin io.Reader) ([]byte, error) {
		if len(args) == 4 && args[3] == "--help" {
			return []byte(help), nil
		}
		return run(ctx, c, args, stdin)
	}
}

func TestResolveArchiveIssueRequiresCurrentProjectIdentity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		issue string
		want  kataArchiveIssueExpectation
	}{
		{"current", `{"project_id":1,"uid":"uid1","short_id":"new1"}`, kataArchiveIssueExpectation{uid: "uid1", short: "new1"}},
		{"moved", `{"project_id":2,"uid":"uid1","short_id":"new1"}`, kataArchiveIssueExpectation{failure: "moved outside"}},
		{"missing identity", `{"short_id":"new1"}`, kataArchiveIssueExpectation{failure: "complete identity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCLIClient(t.TempDir())
			projectCalls := 0
			c.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
				if args[0] == "projects" {
					projectCalls++
					assert.Equal(t, []string{"projects", "show", "--json", "--", "demo"}, args)
					return []byte(`{"project":{"id":1}}`), nil
				}
				assert.Equal(t, []string{"show", "--json", "--project", "demo", "--", "old1"}, args)
				return []byte(`{"issue":` + tc.issue + `}`), nil
			}
			issue, err := c.ResolveArchiveIssue(t.Context(), "demo", "old1")
			if tc.want.failure != "" {
				require.ErrorContains(t, err, tc.want.failure)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want.uid, issue.UID)
			assert.Equal(t, tc.want.short, issue.ShortID)
			// Project ID is cached across subsequent resolutions on the same client.
			_, err = c.ResolveArchiveIssue(t.Context(), "demo", "old1")
			require.NoError(t, err)
			assert.Equal(t, 1, projectCalls)
		})
	}
}

type kataArchiveIssueExpectation struct{ uid, short, failure string }

func TestArchiveRubricListsAndAddsExactBytes(t *testing.T) {
	dir := t.TempDir()
	c := NewCLIClient(dir)
	calls := 0
	c.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
		calls++
		if calls == 1 {
			assert.Equal(t, []string{"docbank", "attachments", "add", "--help"}, args)
			return []byte("Usage: add"), nil
		}
		if calls == 2 {
			assert.Equal(t, []string{"docbank", "attachments", "ls", "--json", "--project", "demo", "--", "abc4"}, args)
			return []byte(`{"attachments":{}}`), nil
		}
		require.Len(t, args, 9)
		assert.Equal(t, []string{"docbank", "attachments", "add", "--json", "--project", "demo", "--", "abc4", args[8]}, args)
		assert.Equal(t, "roborev-rubric.example.0123456789abcdef.md", filepath.Base(args[8]))
		data, err := os.ReadFile(args[8])
		require.NoError(t, err)
		assert.Equal(t, []byte("rubric\n"), data)
		return []byte(`{"results":[{"attachment_id":"attachment.test"}]}`), nil
	}
	issue := ArchiveIssue{UID: "uid1", ShortID: "abc4"}
	require.NoError(t, c.ArchiveRubric(t.Context(), "demo", issue, "roborev-rubric.example.0123456789abcdef.md", []byte("rubric\n")))
	assert.Equal(t, 3, calls)
}

func TestArchiveRubricReportsAddFailure(t *testing.T) {
	for _, tc := range []struct {
		name, help string
		operations []string
	}{
		{"legacy", "Usage: add", []string{"ls", "add"}},
		{"reuse", "  --reuse-existing  reuse\n", []string{"add"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCLIClient(t.TempDir())
			var operations []string
			c.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
				operations = append(operations, args[2])
				if args[2] == "ls" {
					return []byte(`{"attachments":{}}`), nil
				}
				return nil, ErrDocbankNotConfigured
			}
			stubArchiveHelp(c, tc.help)
			issue := ArchiveIssue{UID: "uid1", ShortID: "abc4"}
			require.ErrorIs(t, c.ArchiveRubric(t.Context(), "demo", issue, "rubric.md", []byte("rubric\n")), ErrDocbankNotConfigured)
			assert.Equal(t, tc.operations, operations)
		})
	}
}

func TestArchiveRubricSerializesConcurrentAdds(t *testing.T) {
	firstClient := NewCLIClient(t.TempDir())
	secondClient := NewCLIClient(t.TempDir())
	var firstList, release chan struct{}
	calls := 0
	adds := 0
	var mu sync.Mutex
	run := func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
		if args[2] == "ls" {
			mu.Lock()
			calls++
			first := calls == 1
			added := adds > 0
			mu.Unlock()
			if first {
				close(firstList)
				<-release
			}
			if added {
				return []byte(`{"attachments":{"one":{"name":"rubric.md"}}}`), nil
			}
			return []byte(`{"attachments":{}}`), nil
		}
		mu.Lock()
		adds++
		mu.Unlock()
		return []byte(`{"results":[{"attachment_id":"attachment.test"}]}`), nil
	}
	firstClient.run = run
	secondClient.run = run
	stubArchiveHelp(firstClient, "Usage: add")
	stubArchiveHelp(secondClient, "Usage: add")
	issue := ArchiveIssue{UID: "uid1", ShortID: "abc4"}
	synctest.Test(t, func(t *testing.T) {
		prev := archiveSem
		archiveSem = make(chan struct{}, 1)
		defer func() { archiveSem = prev }()
		firstList = make(chan struct{})
		release = make(chan struct{})
		result := make(chan error, 2)
		go func() {
			result <- firstClient.ArchiveRubric(t.Context(), "demo", issue, "rubric.md", []byte("rubric\n"))
		}()
		<-firstList
		go func() {
			result <- secondClient.ArchiveRubric(t.Context(), "demo", issue, "rubric.md", []byte("rubric\n"))
		}()
		synctest.Wait()
		close(release)
		require.NoError(t, <-result)
		require.NoError(t, <-result)
	})
	assert.Equal(t, 2, calls)
	assert.Equal(t, 1, adds)
}

func TestArchiveRubricCancelWaitingForLock(t *testing.T) {
	firstClient := NewCLIClient(t.TempDir())
	secondClient := NewCLIClient(t.TempDir())
	started := make(chan struct{})
	release := make(chan struct{})
	firstClient.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
		if args[2] == "ls" {
			close(started)
			<-release
			return []byte(`{"attachments":{"one":{"name":"rubric.md"}}}`), nil
		}
		return nil, nil
	}
	stubArchiveHelp(firstClient, "Usage: add")
	secondClient.run = firstClient.run
	issue := ArchiveIssue{UID: "uid1", ShortID: "abc4"}
	done := make(chan error, 1)
	go func() { done <- firstClient.ArchiveRubric(t.Context(), "demo", issue, "rubric.md", []byte("rubric\n")) }()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, secondClient.ArchiveRubric(ctx, "demo", issue, "rubric.md", []byte("rubric\n")), context.Canceled)
	close(release)
	require.NoError(t, <-done)
}

func TestAttachmentReuseDetection(t *testing.T) {
	for _, tc := range []struct {
		help string
		want bool
	}{
		{"  --reuse-existing   reuse an attachment\n", true},
		{"      --reuse-existing[=true|false]   reuse an attachment\n", true},
		{"  --reuse-existing=true   reuse an attachment\n", true},
		{"  --reuse-existing-extra[=true|false]  no\n", false},
		{"  --reuse-existing-extra  no\n", false},
		{"Use --reuse-existing to reuse\n", false},
		{"  --other string   mentions --reuse-existing\n", false},
	} {
		t.Run(tc.help, func(t *testing.T) {
			c := NewCLIClient(t.TempDir())
			calls := 0
			c.run = func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
				calls++
				assert.Equal(t, []string{"docbank", "attachments", "add", "--help"}, args)
				return []byte(tc.help), nil
			}
			got, err := c.supportsAttachmentReuse(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			got, err = c.supportsAttachmentReuse(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestAttachmentReuseProbeFailureRetries(t *testing.T) {
	for _, failure := range []error{ErrUnavailable, context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			c := NewCLIClient(t.TempDir())
			calls := 0
			c.run = func(_ context.Context, _ *CLIClient, _ []string, _ io.Reader) ([]byte, error) {
				calls++
				if calls == 1 {
					return nil, failure
				}
				return []byte("  --reuse-existing  reuse\n"), nil
			}
			_, err := c.supportsAttachmentReuse(t.Context())
			require.ErrorIs(t, err, failure)
			got, err := c.supportsAttachmentReuse(t.Context())
			require.NoError(t, err)
			assert.True(t, got)
			assert.Equal(t, 2, calls)
		})
	}
}

func TestArchiveRubricAtomicConcurrentClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan []string, 2)
		release := make(chan struct{})
		results := make(chan error, 2)
		run := func(_ context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
			if args[2] != "add" {
				return nil, fmt.Errorf("unexpected attachment command: %v", args)
			}
			data, err := os.ReadFile(args[9])
			if err != nil {
				return nil, err
			}
			assert.Equal(t, []byte("rubric\n"), data)
			entered <- append([]string(nil), args...)
			<-release
			return []byte(`{"results":[{"attachment_id":"attachment.test"}]}`), nil
		}
		for range 2 {
			c := NewCLIClient(t.TempDir())
			c.run = run
			stubArchiveHelp(c, "  --reuse-existing  reuse\n")
			go func() {
				results <- c.ArchiveRubric(t.Context(), "demo", ArchiveIssue{UID: "uid1", ShortID: "abc4"}, "rubric.md", []byte("rubric\n"))
			}()
		}
		synctest.Wait()
		assert.Len(t, entered, 2)
		close(release)
		require.NoError(t, <-results)
		require.NoError(t, <-results)
		for range 2 {
			args := <-entered
			require.Len(t, args, 10)
			assert.Equal(t, []string{"docbank", "attachments", "add", "--json", "--project", "demo", "--reuse-existing", "--", "abc4", args[9]}, args)
		}
	})
}

func TestArchiveRubricProbeUsesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCLIClient(t.TempDir())
		var calls []string
		c.run = func(ctx context.Context, _ *CLIClient, args []string, _ io.Reader) ([]byte, error) {
			calls = append(calls, args[0])
			<-ctx.Done()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := c.ArchiveRubric(ctx, "demo", ArchiveIssue{UID: "uid1", ShortID: "abc4"}, "rubric.md", nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, []string{"docbank"}, calls)
	})
}
