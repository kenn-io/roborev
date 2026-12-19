package agent

import (
	"bufio"
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadCodexModelCatalog(t *testing.T) {
	responses := `{"method":"account/updated"}
{"id":"initialize","result":{}}
{"id":"models","result":{"data":[{"id":"first-entry","model":"visible-model"},{"model":"internal-model","hidden":true}],"nextCursor":"second-page"}}
{"id":"models","result":{"data":[{"model":"visible-model"},{"model":"another-model"}],"nextCursor":null}}
`
	var requests bytes.Buffer
	models, err := readCodexModelCatalog(&requests, bufio.NewReader(strings.NewReader(responses)))
	require.NoError(t, err)
	assert.Equal(t, []string{"visible-model", "another-model"}, models)

	lines := strings.Split(strings.TrimSpace(requests.String()), "\n")
	require.Len(t, lines, 4)
	assert.JSONEq(t, `{"id":"initialize","method":"initialize","params":{"clientInfo":{"name":"roborev","version":"1"}}}`, lines[0])
	assert.JSONEq(t, `{"method":"initialized"}`, lines[1])
	assert.JSONEq(t, `{"id":"models","method":"model/list","params":{"includeHidden":false}}`, lines[2])
	assert.JSONEq(t, `{"id":"models","method":"model/list","params":{"cursor":"second-page","includeHidden":false}}`, lines[3])
}

func TestReadCodexModelCatalogDropsIncompleteResult(t *testing.T) {
	responses := `{"id":"initialize","result":{}}
{"id":"models","result":{"data":[{"model":"partial-model"}],"nextCursor":"second-page"}}
{"id":"models","error":{"code":-32601,"message":"Unsupported request"}}
`
	var requests bytes.Buffer
	models, err := readCodexModelCatalog(&requests, bufio.NewReader(strings.NewReader(responses)))
	require.Error(t, err)
	assert.Empty(t, models)
}
