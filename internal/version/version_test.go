package version

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetVersionFromVCS(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{
			name: "module version",
			info: &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}},
			ok:   true,
			want: "v1.2.3",
		},
		{
			name: "short revision with dirty suffix",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: settingRevision, Value: "abcdef1234567890"},
				{Key: settingModified, Value: "true"},
			}},
			ok:   true,
			want: "abcdef1-dirty",
		},
		{
			name: "no build info",
			ok:   false,
			want: defaultVersion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalReader := readBuildInfo
			readBuildInfo = func() (*debug.BuildInfo, bool) { return tt.info, tt.ok }
			t.Cleanup(func() { readBuildInfo = originalReader })

			require.Equal(t, tt.want, getVersionFromVCS())
		})
	}
}
