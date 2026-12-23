package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/roborev/internal/agentname"
)

// UpdateGlobalFields edits settings while retaining the rest of the file.
func UpdateGlobalFields(path string, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	original, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	original, values, err = prepareBudgetSettings(original, values)
	if err != nil {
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
	data := body.Bytes()
	header, err := tomlv2.Marshal(added)
	if err != nil {
		return err
	}
	data = append(header, data...)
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

// settingsKeyParts keeps the agent name as one TOML key, including its dots.
func settingsKeyParts(key string) []string {
	const costs = "budget.agent_costs."
	if name, ok := strings.CutPrefix(key, costs); ok {
		return []string{"budget", "agent_costs", name}
	}
	return strings.Split(key, ".")
}

// prepareBudgetSettings updates only the budget fields controlled by Settings.
func prepareBudgetSettings(data []byte, values map[string]any) ([]byte, map[string]any, error) {
	budget, changed := values["budget"].(BudgetConfig)
	if !changed {
		return data, values, nil
	}
	values = maps.Clone(values)
	delete(values, "budget")
	var decoded map[string]any
	if err := tomlv2.Unmarshal(data, &decoded); err != nil {
		return nil, nil, err
	}
	old, _ := decoded["budget"].(map[string]any)
	costs, _ := old["agent_costs"].(map[string]any)
	spelling := make(map[string]string, len(costs))
	for name := range costs {
		spelling[agentname.Canonical(name)] = name
	}
	updatedCosts := make(BudgetAgentCosts, len(budget.AgentCosts))
	for name, cost := range budget.AgentCosts {
		if existing, ok := spelling[agentname.Canonical(name)]; ok {
			name = existing
		}
		updatedCosts[name] = cost
	}
	budget.AgentCosts = updatedCosts
	updates := map[string]any{"budget.enabled": budget.Enabled, "budget.daily_limit_cents": budget.DailyLimitCents, "budget.reserve_floor_cents": budget.ReserveFloorCents}
	for name := range costs {
		updates["budget.agent_costs."+name] = nil
	}
	for name, cost := range budget.AgentCosts {
		key := "budget.agent_costs." + name
		if oldCost, ok := costs[name].(int64); ok && oldCost == int64(cost) {
			delete(updates, key)
		} else {
			updates[key] = cost
		}
	}
	// Inline tables are single expressions, so update their decoded values as a unit.
	var p unstable.Parser
	p.Reset(data)
	var table []string
	for p.NextExpression() {
		expr := p.Expression()
		if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
			table = nodeKeys(expr)
			continue
		}
		if expr.Kind != unstable.KeyValue || expr.Value().Kind != unstable.InlineTable {
			continue
		}
		path := append(slices.Clone(table), nodeKeys(expr)...)
		var value any
		switch {
		case slices.Equal(path, []string{"budget"}):
			old["enabled"] = budget.Enabled
			old["daily_limit_cents"] = budget.DailyLimitCents
			old["reserve_floor_cents"] = budget.ReserveFloorCents
			old["agent_costs"] = budget.AgentCosts
			value = old
			clear(updates)
		case slices.Equal(path, []string{"budget", "agent_costs"}):
			value = budget.AgentCosts
			for key := range updates {
				if strings.HasPrefix(key, "budget.agent_costs.") {
					delete(updates, key)
				}
			}
		default:
			continue
		}
		var encoded bytes.Buffer
		if err := tomlv2.NewEncoder(&encoded).SetTablesInline(true).Encode(map[string]any{"value": value}); err != nil {
			return nil, nil, err
		}
		replacement := bytes.TrimSpace(encoded.Bytes()[bytes.IndexByte(encoded.Bytes(), '=')+1:])
		v := expr.Value()
		start, end := int(v.Raw.Offset), int(expr.Raw.Offset+expr.Raw.Length)
		data = slices.Concat(data[:start], replacement, data[end:])
		break
	}
	if err := p.Error(); err != nil {
		return nil, nil, err
	}
	// Reparse after every edit so offsets and table anchors remain current.
	keys := make([]string, 0, len(updates))
	for key := range updates {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		parts := settingsKeyParts(key)
		value := updates[key]
		var parser unstable.Parser
		parser.Reset(data)
		table = nil
		found := false
		anchor := -1
		prefix := parts
		for parser.NextExpression() {
			expr := parser.Expression()
			if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
				table = nodeKeys(expr)
				if slices.Equal(table, parts[:len(parts)-1]) || (len(parts) == 3 && len(prefix) != 1 && slices.Equal(table, []string{"budget"})) {
					anchor = settingsLineEnd(data, settingsKeyEnd(expr))
					prefix = parts[len(table):]
				}
				continue
			}
			if expr.Kind != unstable.KeyValue {
				continue
			}
			path := append(slices.Clone(table), nodeKeys(expr)...)
			if len(table) == 0 && len(path) > 1 && path[0] == "budget" && anchor < 0 {
				anchor = settingsLineEnd(data, int(expr.Raw.Offset+expr.Raw.Length))
				prefix = parts
			}
			if !slices.Equal(path, parts) {
				continue
			}
			found = true
			if value == nil {
				start := bytes.LastIndexByte(data[:expr.Raw.Offset], '\n') + 1
				end := settingsLineEnd(data, int(expr.Raw.Offset+expr.Raw.Length))
				data = slices.Concat(data[:start], data[end:])
				break
			}
			encoded, err := tomlv2.Marshal(map[string]any{"value": value})
			if err != nil {
				return nil, nil, err
			}
			v := expr.Value()
			start, end := int(v.Raw.Offset), int(expr.Raw.Offset+expr.Raw.Length)
			replacement := bytes.TrimSpace(encoded[bytes.IndexByte(encoded, '=')+1:])
			data = slices.Concat(data[:start], replacement, data[end:])
			break
		}
		if err := parser.Error(); err != nil {
			return nil, nil, err
		}
		if found || value == nil {
			continue
		}
		if anchor < 0 {
			anchor = len(data)
			if anchor > 0 && data[anchor-1] != '\n' {
				data = append(data, '\n')
			}
			data = append(data, []byte("[budget]\n")...)
			anchor = len(data)
			prefix = parts[1:]
		}
		// Encode the final key separately to quote agent names containing dots.
		encoded, err := tomlv2.Marshal(map[string]any{prefix[len(prefix)-1]: value})
		if err != nil {
			return nil, nil, err
		}
		if len(prefix) > 1 {
			encoded = append([]byte(strings.Join(prefix[:len(prefix)-1], ".")+"."), encoded...)
		}
		if anchor > 0 && data[anchor-1] != '\n' {
			encoded = append([]byte("\n"), encoded...)
		}
		data = slices.Concat(data[:anchor], encoded, data[anchor:])
	}
	return data, values, nil
}

func nodeKeys(expr *unstable.Node) []string {
	var result []string
	iter := expr.Key()
	for iter.Next() {
		result = append(result, string(iter.Node().Data))
	}
	return result
}

func settingsLineEnd(data []byte, offset int) int {
	if n := bytes.IndexByte(data[offset:], '\n'); n >= 0 {
		return offset + n + 1
	}
	return len(data)
}

func settingsKeyEnd(expr *unstable.Node) int {
	iter := expr.Key()
	end := 0
	for iter.Next() {
		node := iter.Node()
		end = int(node.Raw.Offset + node.Raw.Length)
	}
	return end
}

// UpdateGlobalField validates the edited file before replacing the original.
func UpdateGlobalField(path string, cfg *Config, key string) error {
	field, err := FindFieldByTOMLKey(reflect.ValueOf(cfg).Elem(), key)
	if err != nil {
		return err
	}
	value := field.Interface()
	if name, ok := strings.CutPrefix(key, "budget.agent_costs."); ok {
		if _, exists := cfg.Budget.AgentCosts[name]; !exists {
			value = nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	edited, err := editField[Config](data, key, value)
	if err != nil {
		return fmt.Errorf("cannot set %s without losing existing TOML: %w", key, err)
	}
	if err := writeGlobalFile(path, edited, true); err != nil {
		return fmt.Errorf("cannot set %s: %w", key, err)
	}
	return nil
}

// UpdateRepoFieldChecked checks the exact edited TOML, including explicit zero values,
// against the original before replacing the file.
func UpdateRepoFieldChecked(path string, cfg *RepoConfig, key string, check func(*RepoConfig, map[string]any, *RepoConfig, map[string]any) error) error {
	field, err := FindFieldByTOMLKey(reflect.ValueOf(cfg).Elem(), key)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(RepoConfigPath(filepath.Dir(path)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	edited, err := editField[RepoConfig](data, key, field.Interface())
	if err != nil {
		return fmt.Errorf("cannot set %s without losing existing TOML: %w", key, err)
	}
	next, raw, err := decodeRepoFile(edited, check != nil)
	if err != nil {
		return fmt.Errorf("cannot set %s: %w", key, err)
	}
	if check != nil {
		prev, oldRaw, err := decodeRepoFile(data, true)
		if err != nil {
			return err
		}
		if err := check(prev, oldRaw, next, raw); err != nil {
			return err
		}
	}
	return writeRepoFile(path, edited)
}

// Leave comments attached to the setting or table immediately below them.
func headerEnd(data []byte) int {
	end := 0
	for line := range bytes.Lines(data) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 && end > 0 {
			return end
		}
		if len(trimmed) > 0 && trimmed[0] != '#' {
			return 0
		}
		end += len(line)
	}
	return end
}

func editField[T any](data []byte, key string, value any) ([]byte, error) {
	parts := settingsKeyParts(key)
	leaf := parts[len(parts)-1]
	var encoded []byte
	if value != nil {
		var buf bytes.Buffer
		if err := tomlv2.NewEncoder(&buf).SetTablesInline(true).Encode(map[string]any{"value": value}); err != nil {
			return nil, err
		}
		encoded = buf.Bytes()
	}
	var parser unstable.Parser
	parser.KeepComments = true
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	parser.Reset(data)
	var table []string
	var match fieldMatch
	anchor, depth := headerEnd(data), 0
	for parser.NextExpression() {
		expr := parser.Expression()
		switch expr.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = nodeKeys(expr)
			matches, err := fieldPrefix(table, parts)
			if err != nil {
				return nil, err
			}
			if matches && len(table) > depth && len(table) < len(parts) {
				anchor = settingsLineEnd(data, settingsKeyEnd(expr))
				depth = len(table)
			}
		case unstable.KeyValue:
			if err := match.find(&parser, expr, table, parts, data, encoded); err != nil {
				return nil, err
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	if match.name != "" {
		return match.edited, nil
	}
	if value == nil {
		return data, nil
	}
	encoded = append([]byte(tomlOverrideKeySegment(leaf)), encoded[len("value"):]...)
	if depth < len(parts)-1 {
		for i := depth; i < len(parts)-1; i++ {
			parts[i] = tomlOverrideKeySegment(parts[i])
		}
		encoded = append([]byte(strings.Join(parts[depth:len(parts)-1], ".")+"."), encoded...)
	}
	if len(data) == 0 {
		for f := range reflect.TypeFor[T]().Fields() {
			if getTOMLKey(f) == key && f.Tag.Get("comment") != "" {
				encoded = append([]byte("# "+f.Tag.Get("comment")+"\n"), encoded...)
				break
			}
		}
	}
	if anchor > 0 && data[anchor-1] != '\n' {
		encoded = append([]byte("\n"), encoded...)
	}
	if bytes.Contains(data, []byte("\r\n")) {
		encoded = bytes.ReplaceAll(encoded, []byte("\n"), []byte("\r\n"))
	}
	return slices.Concat(data[:anchor], encoded, data[anchor:]), nil
}

func fieldPrefix(path, parts []string) (bool, error) {
	for i, name := range path[:min(len(path), len(parts))] {
		if name == parts[i] {
			continue
		}
		agent := i == 1 && parts[0] == "acp" || i == 2 && parts[0] == "budget" && parts[1] == "agent_costs"
		if !agent && strings.EqualFold(name, parts[i]) {
			return false, fmt.Errorf("%s conflicts with %s in capitalization", strings.Join(path[:i+1], "."), strings.Join(parts[:i+1], "."))
		}
		return false, nil
	}
	return true, nil
}

type fieldMatch struct {
	name   string
	edited []byte
}

func (m *fieldMatch) find(parser *unstable.Parser, expr *unstable.Node, table, parts []string, data, encoded []byte) error {
	path := append(slices.Clone(table), nodeKeys(expr)...)
	prefix := path[:min(len(path), len(parts))]
	if matches, err := fieldPrefix(prefix, parts); err != nil || !matches {
		return err
	}
	if len(path) == len(parts) {
		return m.replace(parser, expr, strings.Join(path, "."), data, encoded)
	}
	if len(path) < len(parts) && expr.Value().Kind == unstable.InlineTable {
		if err := m.scanInline(parser, expr, path, parts, data, encoded); err != nil || m.edited != nil || encoded == nil {
			return err
		}
	}
	return fmt.Errorf("would overwrite %s", strings.Join(prefix, "."))
}

func (m *fieldMatch) scanInline(parser *unstable.Parser, expr *unstable.Node, path, parts []string, data, encoded []byte) error {
	children := expr.Value().Children()
	for children.Next() {
		if child := children.Node(); child.Kind == unstable.KeyValue {
			if err := m.find(parser, child, path, parts, data, encoded); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *fieldMatch) replace(parser *unstable.Parser, expr *unstable.Node, name string, data, encoded []byte) error {
	if m.edited != nil {
		return fmt.Errorf("ambiguous assignments %s and %s", m.name, name)
	}
	m.name = name
	end := int(expr.Raw.Offset + expr.Raw.Length)
	if encoded == nil {
		m.edited = removeAssignment(data, int(expr.Raw.Offset), end)
		return nil
	}
	start := settingsKeyEnd(expr)
	start += bytes.IndexByte(data[start:end], '=') + 1
	for start < end && (data[start] == ' ' || data[start] == '\t') {
		start++
	}
	replacement := bytes.TrimSpace(encoded[bytes.IndexByte(encoded, '=')+1:])
	m.edited = slices.Concat(data[:start], settingsValue(parser, expr.Value(), replacement), data[end:])
	return nil
}

func removeAssignment(data []byte, start, end int) []byte {
	before := bytes.TrimRight(data[:start], " \t")
	after := bytes.TrimLeft(data[end:], " \t")
	if rest, ok := bytes.CutPrefix(after, []byte(",")); ok {
		return slices.Concat(data[:start], bytes.TrimLeft(rest, " \t"))
	}
	if rest, ok := bytes.CutSuffix(before, []byte(",")); ok {
		return slices.Concat(rest, data[end:])
	}
	return slices.Concat(data[:start], data[end:])
}
