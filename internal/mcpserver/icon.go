package mcpserver

import (
	_ "embed"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kit/mcpidentity"
)

// serverIconPNG is the browser app's favicon rendered at 256x256.
// Regenerate from the repository root with:
//
// rsvg-convert -w 256 -h 256 web/src/assets/favicon.svg -o /tmp/roborev-icon.png
// magick /tmp/roborev-icon.png -strip -define png:exclude-chunks=date,time internal/mcpserver/assets/icon.png
//
//go:embed assets/icon.png
var serverIconPNG []byte

var serverIdentity = mustServerIdentity()

func mustServerIdentity() *mcpidentity.Identity {
	id, err := mcpidentity.New(mcp.Implementation{
		Name:       "roborev",
		WebsiteURL: "https://roborev.io",
	}, serverIconPNG)
	if err != nil {
		panic(err)
	}
	return id
}

func serverImplementation(version string) *mcp.Implementation {
	impl := serverIdentity.Implementation()
	impl.Version = version
	return impl
}
