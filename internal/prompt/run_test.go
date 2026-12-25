package prompt

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunTaskWithPipedDiff(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	const diff = "diff --git a/a.py b/a.py\n+print(1)\n"
	_, err = io.WriteString(w, diff)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	task, err := ReadRunTask(t.Context(), []string{"Summarize this change"}, r)
	require.NoError(t, err)
	assert.Equal(t, "Summarize this change\n\n"+diff, task)
}

func TestRunTaskWithClosedStdin(t *testing.T) {
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	task, err := ReadRunTask(t.Context(), []string{"Summarize this change"}, f)
	require.NoError(t, err)
	assert.Equal(t, "Summarize this change", task)
	_, err = ReadRunTask(t.Context(), nil, f)
	assert.ErrorContains(t, err, "unable to read stdin")
}
