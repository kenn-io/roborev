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
			name:   "start with old column settings",
			before: kept + "# columns\nhidden_columns = ['addressed']\ncolumn_order = ['addressed']\n",
			want:   kept + "# columns\n",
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
