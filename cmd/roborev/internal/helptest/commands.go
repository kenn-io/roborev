// Package helptest parses CLI examples for tests.
package helptest

import (
	"fmt"
	"strings"
	"unicode"
)

// AdvertisedCommands tokenizes documented shell snippets without starting a
// shell. Quoted words, placeholders, comments, pipelines, and continuations are
// preserved; </dev/null is dropped and other input redirections are errors. Only roborev invocations are returned. No expansion is performed.
func AdvertisedCommands(source string) ([][]string, error) {
	var commands [][]string
	var words []string
	var word strings.Builder
	var quote rune
	started, comment, escaped := false, false, false
	flushWord := func() {
		if started {
			words = append(words, word.String())
			word.Reset()
			started = false
		}
	}
	flushCommand := func() {
		flushWord()
		if len(words) > 0 && words[0] == "roborev" {
			commands = append(commands, words[1:])
		}
		words = nil
	}
	runes := []rune(source)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if comment {
			if r == '\n' {
				comment = false
				flushCommand()
			}
			continue
		}
		if escaped {
			if r != '\n' {
				word.WriteRune(r)
				started = true
			}
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
			started = true
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			started = true
			continue
		}
		if r == '#' && !started {
			comment = true
			continue
		}
		if r == '<' && !started { // Angle-bracket placeholders are argument text, not redirections.
			end := i + 1
			for end < len(runes) && runes[end] != '>' && !unicode.IsSpace(runes[end]) {
				end++
			}
			if string(runes[i:end]) == "</dev/null" { // The shell consumes this; it is not an argument.
				i = end - 1
				continue
			}
			if end >= len(runes) || runes[end] != '>' {
				return nil, fmt.Errorf("unsupported shell redirection")
			}
			word.WriteString(string(runes[i : end+1]))
			started = true
			i = end
			continue
		}
		if r == '\n' || r == ';' || r == '|' || r == '&' {
			flushCommand()
			continue
		}
		if unicode.IsSpace(r) {
			flushWord()
			continue
		}
		word.WriteRune(r)
		started = true
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("unterminated shell quote or escape")
	}
	flushCommand()
	return commands, nil
}
