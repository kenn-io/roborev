package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kit/atomicfile"
)

type settingsEdit struct {
	start, end int
	text       []byte
}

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
	var edits []settingsEdit
	seen := make(map[string]bool)
	inTable := false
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
		if !keys.Next() {
			continue
		}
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
		eq := bytes.IndexByte(encoded, '=')
		if eq < 0 {
			return fmt.Errorf("cannot encode %s", key)
		}
		start := int(keyNode.Raw.Offset + keyNode.Raw.Length)
		end := int(expr.Raw.Offset + expr.Raw.Length)
		if expr.Value().Kind == unstable.Array && bytes.Contains(original[start:end], []byte("#")) {
			return fmt.Errorf("cannot edit %s with comments inside its value", key)
		}
		separator := bytes.IndexByte(original[start:end], '=')
		if separator < 0 {
			return fmt.Errorf("cannot locate value for %s", key)
		}
		start += separator + 1
		edits = append(edits, settingsEdit{start, end, append([]byte(" "), bytes.TrimSpace(encoded[eq+1:])...)})
		seen[key] = true
	}
	if err := parser.Error(); err != nil {
		return err
	}
	var added bytes.Buffer
	var keys []string
	for key := range values {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		encoded, err := tomlv2.Marshal(map[string]any{key: values[key]})
		if err != nil {
			return err
		}
		added.Write(encoded)
	}
	slices.SortFunc(edits, func(a, b settingsEdit) int { return b.start - a.start })
	data := bytes.Clone(original)
	for _, edit := range edits {
		data = append(append(bytes.Clone(data[:edit.start]), edit.text...), data[edit.end:]...)
	}
	data = append(added.Bytes(), data...)
	var validated map[string]any
	if err := tomlv2.Unmarshal(data, &validated); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".roborev-config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(f.Name(), path)
}
