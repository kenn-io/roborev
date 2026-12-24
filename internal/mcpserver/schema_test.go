package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolschema"
)

func TestToolSchemas(t *testing.T) {
	t.Parallel()
	server := New(&fakeBackend{}, "test", nil)
	require.NoError(t, mcptoolschema.Check(t.Context(), server.mcp))
}
