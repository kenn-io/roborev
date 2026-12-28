package tui

import (
	"os"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestViewChangesKeepTheRestOfTheConfigFile(t *testing.T) { //nolint:paralleltest // t.Setenv of ROBOREV_DATA_DIR
	const kept = "# work laptop\nmax_workers = 2\nfuture_setting = true\n"
	save := func(t *testing.T, cmd tea.Cmd) {
		require.Nil(t, cmd())
	}
	disabled := func() model { return newModel(localhostEndpoint, withExternalIODisabled()) }
	tests := []struct {
		name         string
		before, want string
		act          func(t *testing.T)
	}{
		{
			name:   "resize the split list",
			before: kept,
			want:   kept + "\n[tui]\nsplit_list_width = 50\n",
			act: func(t *testing.T) {
				m := disabled()
				m.splitListWidth = 50
				save(t, m.saveSplitListWidth())
			},
		},
		{
			name:   "hide a column",
			before: "# columns\nhidden_columns = ['repo']\ncolumn_config_version = 1\n" + kept,
			want:   "# columns\nhidden_columns = ['branch']\ncolumn_config_version = 1\n" + kept,
			act: func(t *testing.T) {
				m := disabled()
				m.hiddenColumns = map[int]bool{colBranch: true}
				save(t, m.saveColumnOptions())
			},
		},
		{
			name:   "turn borders on",
			before: kept,
			want:   kept + "column_borders = true\n",
			act: func(t *testing.T) {
				m := disabled()
				m.colBordersOn = true
				save(t, m.saveColumnOptions())
			},
		},
		{
			name:   "reorder the queue and task columns",
			before: kept,
			want:   kept + "column_order = ['branch', 'ref']\ntask_column_order = ['job', 'status']\n",
			act: func(t *testing.T) {
				m := disabled()
				m.columnOrder = []int{colBranch, colRef}
				m.taskColumnOrder = []int{tcolJobID, tcolStatus}
				save(t, m.saveColumnOptions())
			},
		},
		{
			name:   "start with old column settings",
			before: kept + "# columns\nhidden_columns = ['addressed']\ncolumn_order = ['addressed']\n",
			want:   kept + "# columns\n",
			act: func(t *testing.T) {
				close(newModel(localhostEndpoint).sseStop)
			},
		},
		{
			name:   "resize with a capitalized table",
			before: kept + "[TUI]\nSplit_List_Width = 40\n",
			want:   kept + "[TUI]\nSplit_List_Width = 50\n",
			act: func(t *testing.T) {
				m := disabled()
				m.splitListWidth = 50
				save(t, m.saveSplitListWidth())
			},
		},
		{
			name:   "turn borders on with a capitalized setting",
			before: "Column_Borders = false\n" + kept,
			want:   "Column_Borders = true\n" + kept,
			act: func(t *testing.T) {
				m := disabled()
				m.colBordersOn = true
				save(t, m.saveColumnOptions())
			},
		},
		{
			name:   "migrate a capitalized old setting",
			before: kept + "Hidden_Columns = ['addressed']\ncolumn_order = [] # keep\n",
			want:   kept + "column_order = [] # keep\n",
			act: func(t *testing.T) {
				close(newModel(localhostEndpoint).sseStop)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(tt.before), 0o600))

			tt.act(t)

			got, err := os.ReadFile(config.GlobalConfigPath())
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestResizeWithUnloadableConfigLeavesTheFile(t *testing.T) { //nolint:paralleltest // t.Setenv of ROBOREV_DATA_DIR
	const before = "# work laptop\ntui = \"typo\"\n"
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(before), 0o600))
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.splitListWidth = 50

	msg, ok := m.saveSplitListWidth()().(configSaveErrMsg)

	require.True(t, ok, "expected a config save error")
	require.ErrorContains(t, msg.err, "load config")
	got, err := os.ReadFile(config.GlobalConfigPath())
	require.NoError(t, err)
	assert.Equal(t, before, string(got))
}
