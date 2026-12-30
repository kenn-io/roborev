// Package texttable prints the CLI's column tables.
package texttable

import (
	"bytes"
	"io"
	"strings"

	"go.kenn.io/kit/tui/termtext"
)

// Writer takes tab-separated lines, as text/tabwriter does, and lays them out on
// Flush with columns measured in terminal cells, so wide characters stay aligned.
type Writer struct {
	bytes.Buffer
	out io.Writer
}

// NewWriter returns a Writer that prints its table to out.
func NewWriter(out io.Writer) *Writer {
	return &Writer{out: out}
}

// Flush writes the buffered lines as a table and empties the buffer.
func (w *Writer) Flush() error {
	var rows [][]string
	for line := range strings.Lines(w.String()) {
		rows = append(rows, strings.Split(strings.TrimSuffix(line, "\n"), "\t"))
	}
	w.Reset()
	return termtext.WriteTable(w.out, rows)
}
