package config

import (
	"bytes"
	"errors"
	"fmt"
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
		encoded, err := tomlv2.Marshal(map[string]any{key: value})
		if err != nil {
			return err
		}
		start := int(keyNode.Raw.Offset + keyNode.Raw.Length)
		end := int(expr.Raw.Offset + expr.Raw.Length)
		if expr.Value().Kind == unstable.Array && bytes.Contains(original[start:end], []byte("#")) {
			return fmt.Errorf("cannot edit %s with comments inside its value", key)
		}
		start += bytes.IndexByte(original[start:end], '=') + 1
		body.Write(original[last:start])
		body.WriteString(" ")
		body.Write(bytes.TrimSpace(encoded[bytes.IndexByte(encoded, '=')+1:]))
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
