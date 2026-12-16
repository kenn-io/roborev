package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/testutil/gitstub"
)

func TestGitUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.NoError(t, GitUnavailable(ctx, exec.ErrNotFound))
	assert.ErrorContains(t, GitUnavailable(t.Context(), fmt.Errorf("lookup: %w", exec.ErrNotFound)), "can't run Git")
	assert.NoError(t, GitUnavailable(t.Context(), errors.New("other error")))

	for _, tc := range []struct {
		name, script            string
		missingDir, unavailable bool
	}{
		{"exit 1", "#!/bin/sh\nexit 1\n", false, true},
		{"exit 128", "#!/bin/sh\nexit 128\n", false, false},
		{"missing interpreter", "#!/no/such/interpreter\n", false, true},
		{"missing directory", "#!/bin/sh\nexit 1\n", true, false},
		{"signal", "#!/bin/sh\nkill -KILL $$\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gitstub.Set(t, tc.script)
			if tc.missingDir {
				dir = filepath.Join(dir, "missing")
			}
			_, err := gitrepo.Root(t.Context(), dir)
			require.Error(t, err)
			if tc.unavailable {
				assert.ErrorContains(t, GitUnavailable(t.Context(), err), "can't run Git")
			} else {
				assert.NoError(t, GitUnavailable(t.Context(), err))
			}
		})
	}
}
