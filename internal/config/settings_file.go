package config

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kit/atomicfile"
)

// UpdateGlobalFields edits top-level settings while retaining the rest of the file.
func UpdateGlobalFields(path string, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	original, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var parser unstable.Parser
	parser.KeepComments = true
	parser.Reset(original)
	var body bytes.Buffer
	added := maps.Clone(values)
	last, inTable := 0, false
	for parser.NextExpression() {
		expr := parser.Expression()
		if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
			inTable = true
			continue
		}
		if inTable || expr.Kind != unstable.KeyValue {
			continue
		}
		keys := expr.Key()
		keys.Next()
		keyNode := keys.Node()
		key := string(keyNode.Data)
		if keys.Next() {
			continue
		}
		value, ok := values[key]
		if !ok {
			continue
		}
		if value == nil {
			body.Write(original[last:expr.Raw.Offset])
			last = int(expr.Raw.Offset + expr.Raw.Length)
			delete(added, key)
			continue
		}
		encoded, err := tomlv2.Marshal(map[string]any{key: value})
		if err != nil {
			return err
		}
		start := int(keyNode.Raw.Offset + keyNode.Raw.Length)
		end := int(expr.Raw.Offset + expr.Raw.Length)
		start += bytes.IndexByte(original[start:end], '=') + 1
		body.Write(original[last:start])
		body.WriteString(" ")
		body.Write(settingsValue(&parser, expr.Value(), bytes.TrimSpace(encoded[bytes.IndexByte(encoded, '=')+1:])))
		last = end
		delete(added, key)
	}
	if err := parser.Error(); err != nil {
		return err
	}
	body.Write(original[last:])
	header, err := tomlv2.Marshal(added)
	if err != nil {
		return err
	}
	data := append(header, body.Bytes()...)
	var parsed map[string]any
	if err := tomlv2.Unmarshal(data, &parsed); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPrivate(), atomicfile.WithFollowLink())
}

func settingsValue(parser *unstable.Parser, value *unstable.Node, encoded []byte) []byte {
	if value.Kind != unstable.Array {
		return encoded
	}
	var comments bytes.Buffer
	var collect func(*unstable.Node)
	collect = func(node *unstable.Node) {
		if node.Kind == unstable.Comment {
			comments.WriteString("  ")
			comments.Write(parser.Raw(node.Raw))
			comments.WriteByte('\n')
		}
		children := node.Children()
		for children.Next() {
			collect(children.Node())
		}
	}
	collect(value)
	if comments.Len() == 0 {
		return encoded
	}
	return append(append([]byte("[\n"), comments.Bytes()...), encoded[1:]...)
}
