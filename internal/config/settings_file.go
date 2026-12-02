package config

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	tomlv2 "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kit/atomicfile"
)

// ErrUnsupportedBudgetFormat means a budget edit needs block tables.
var ErrUnsupportedBudgetFormat = errors.New("budget settings require [budget] and [budget.agent_costs] block tables")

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
	last := 0
	var table []string
	for parser.NextExpression() {
		expr := parser.Expression()
		if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
			var parts []string
			keys := expr.Key()
			for keys.Next() {
				parts = append(parts, string(keys.Node().Data))
			}
			table = parts
			continue
		}
		if expr.Kind != unstable.KeyValue {
			continue
		}
		keys := expr.Key()
		var parts []string
		var keyNode *unstable.Node
		for keys.Next() {
			keyNode = keys.Node()
			parts = append(parts, string(keyNode.Data))
		}
		path := append(slices.Clone(table), parts...)
		key := ""
		var value any
		var ok bool
		for candidate, v := range values {
			if slices.Equal(path, settingsKeyParts(candidate)) {
				key, value, ok = candidate, v, true
				break
			}
		}
		if !ok {
			continue
		}
		if value == nil {
			body.Write(original[last:expr.Raw.Offset])
			last = int(expr.Raw.Offset + expr.Raw.Length)
			delete(added, key)
			continue
		}
		encoded, err := tomlv2.Marshal(map[string]any{parts[len(parts)-1]: value})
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
	// Insert dotted keys in their nearest existing table. This also works when
	// another dotted key has already created the parent table implicitly.
	keys := make([]string, 0, len(added))
	for key, value := range added {
		if value != nil {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts := settingsKeyParts(key)
		var p unstable.Parser
		p.Reset(data)
		var table, best []string
		end := len(data)
		bestEnd := end
		for p.NextExpression() {
			expr := p.Expression()
			if expr.Kind != unstable.Table && expr.Kind != unstable.ArrayTable {
				continue
			}
			iter := expr.Key()
			var next []string
			start := 0
			for iter.Next() {
				if len(next) == 0 {
					start = bytes.LastIndexByte(data[:iter.Node().Raw.Offset], '\n') + 1
				}
				next = append(next, string(iter.Node().Data))
			}
			if slices.Equal(table, best) {
				bestEnd = start
			}
			table = next
			if len(table) < len(parts) && slices.Equal(parts[:len(table)], table) && len(table) > len(best) {
				best = slices.Clone(table)
				bestEnd = len(data)
			}
		}
		if err := p.Error(); err != nil {
			return err
		}
		// Keep comments and blank lines with the next table.
		for bestEnd > 0 {
			end := bestEnd - 1
			if data[end] != '\n' {
				break
			}
			start := bytes.LastIndexByte(data[:end], '\n') + 1
			line := bytes.TrimSpace(data[start:end])
			if len(line) != 0 && line[0] != '#' {
				break
			}
			bestEnd = start
		}
		encoded, err := settingsAssignment(parts[len(best):], added[key])
		if err != nil {
			return err
		}
		if bestEnd > 0 && data[bestEnd-1] != '\n' {
			encoded = append([]byte("\n"), encoded...)
		}
		next := make([]byte, 0, len(data)+len(encoded))
		next = append(next, data[:bestEnd]...)
		next = append(next, encoded...)
		next = append(next, data[bestEnd:]...)
		data = next
	}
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
	if strings.HasPrefix(key, costs) {
		return []string{"budget", "agent_costs", strings.TrimPrefix(key, costs)}
	}
	return strings.Split(key, ".")
}

func settingsAssignment(parts []string, value any) ([]byte, error) {
	var names []string
	for _, part := range parts {
		key, err := tomlv2.Marshal(map[string]any{part: 1})
		if err != nil {
			return nil, err
		}
		names = append(names, strings.TrimSpace(string(key[:bytes.IndexByte(key, '=')])))
	}
	encoded, err := tomlv2.Marshal(map[string]any{"value": value})
	if err != nil {
		return nil, err
	}
	return append([]byte(strings.Join(names, ".")+" = "), encoded[bytes.IndexByte(encoded, '=')+2:]...), nil
}

// prepareBudgetSettings limits budget edits to block tables and expands the
// requested budget into individual assignments without touching other values.
func prepareBudgetSettings(data []byte, values map[string]any) ([]byte, map[string]any, error) {
	budget, changed := values["budget"].(BudgetConfig)
	if !changed {
		return data, values, nil
	}
	var parsed struct {
		Budget BudgetConfig `toml:"budget"`
	}
	if err := tomlv2.Unmarshal(data, &parsed); err != nil {
		return nil, nil, err
	}
	var p unstable.Parser
	p.Reset(data)
	var table []string
	hasBudget, hasCosts := false, false
	costsStart := 0
	for p.NextExpression() {
		expr := p.Expression()
		if expr.Kind == unstable.Table || expr.Kind == unstable.ArrayTable {
			table = nil
			headerStart := 0
			iter := expr.Key()
			for iter.Next() {
				if len(table) == 0 {
					headerStart = bytes.LastIndexByte(data[:iter.Node().Raw.Offset], '\n') + 1
				}
				table = append(table, string(iter.Node().Data))
			}
			hasBudget = hasBudget || slices.Equal(table, []string{"budget"})
			if slices.Equal(table, []string{"budget", "agent_costs"}) {
				hasCosts = true
				costsStart = headerStart
			}
			continue
		}
		if expr.Kind != unstable.KeyValue {
			continue
		}
		var parts []string
		iter := expr.Key()
		for iter.Next() {
			parts = append(parts, string(iter.Node().Data))
		}
		if len(table) == 0 && len(parts) > 0 && parts[0] == "budget" || slices.Equal(table, []string{"budget"}) && len(parts) > 0 && (len(parts) > 1 || parts[0] == "agent_costs") {
			return nil, nil, ErrUnsupportedBudgetFormat
		}
	}
	if err := p.Error(); err != nil {
		return nil, nil, err
	}
	values = maps.Clone(values)
	delete(values, "budget")
	values["budget.enabled"] = budget.Enabled
	values["budget.daily_limit_cents"] = budget.DailyLimitCents
	values["budget.reserve_floor_cents"] = budget.ReserveFloorCents
	for name := range parsed.Budget.AgentCosts {
		values["budget.agent_costs."+name] = nil
	}
	for name, cost := range budget.AgentCosts {
		values["budget.agent_costs."+name] = cost
	}
	if !hasBudget {
		if hasCosts {
			for costsStart > 0 {
				end := costsStart - 1
				start := bytes.LastIndexByte(data[:end], '\n') + 1
				if !bytes.HasPrefix(bytes.TrimSpace(data[start:end]), []byte("#")) {
					break
				}
				costsStart = start
			}
			data = slices.Concat(data[:costsStart], []byte("[budget]\n\n"), data[costsStart:])
		} else {
			data = append(data, []byte("\n[budget]\n")...)
		}
	}
	if !hasCosts && len(budget.AgentCosts) > 0 {
		data = append(data, []byte("\n[budget.agent_costs]\n")...)
	}
	return data, values, nil
}
