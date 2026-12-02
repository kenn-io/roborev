package client_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestEnqueueExclusionsWire(t *testing.T) {
	for _, tt := range []struct {
		name   string
		policy *generated.PostCommitExclusions
		want   *daemon.PostCommitExclusions
	}{
		{name: "omitted"},
		{name: "empty", policy: &generated.PostCommitExclusions{}, want: &daemon.PostCommitExclusions{}},
		{name: "branches", policy: &generated.PostCommitExclusions{Branches: []string{"main"}}, want: &daemon.PostCommitExclusions{Branches: []string{"main"}}},
		{name: "patterns", policy: &generated.PostCommitExclusions{Patterns: []string{"*.md"}}, want: &daemon.PostCommitExclusions{Patterns: []string{"*.md"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wire, err := json.Marshal(generated.EnqueueRequest{RepoPath: ".", PostCommitExclusions: tt.policy})
			require.NoError(t, err)
			var request daemon.EnqueueRequest
			require.NoError(t, json.Unmarshal(wire, &request))
			require.Equal(t, tt.want, request.PostCommitExclusions)
		})
	}
}
