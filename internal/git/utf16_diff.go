package git

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// decodeUTF16 decodes UTF-16 bytes into UTF-8 text. It recognizes UTF-16LE and
// UTF-16BE byte order marks automatically, and optionally falls back to Git's
// working-tree-encoding attribute (UTF-16LE, UTF-16BE, UTF-16LE-BOM,
// UTF-16BE-BOM) for BOM-less files read directly from the working tree.
// Non-UTF-16 or binary inputs (odd byte length, UTF-32 BOM, or embedded NUL
// code units) return ("", false).
func decodeUTF16(data []byte, workingTreeEncoding string) (string, bool) {
	if len(data) == 0 {
		return "", true
	}

	var (
		order   binary.ByteOrder
		payload []byte
	)
	switch {
	case len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe:
		// Reject UTF-32LE BOM (FF FE 00 00).
		if len(data) >= 4 && data[2] == 0x00 && data[3] == 0x00 {
			return "", false
		}
		order = binary.LittleEndian
		payload = data[2:]
	case len(data) >= 2 && data[0] == 0xfe && data[1] == 0xff:
		order = binary.BigEndian
		payload = data[2:]
	default:
		switch strings.ToUpper(strings.TrimSpace(workingTreeEncoding)) {
		case "UTF-16LE", "UTF-16LE-BOM":
			order = binary.LittleEndian
			payload = data
		case "UTF-16BE", "UTF-16BE-BOM":
			order = binary.BigEndian
			payload = data
		default:
			return "", false
		}
	}

	if len(payload)%2 != 0 {
		return "", false
	}
	units := make([]uint16, len(payload)/2)
	for i := range units {
		u := order.Uint16(payload[i*2 : i*2+2])
		if u == 0 {
			return "", false
		}
		units[i] = u
	}
	return string(utf16.Decode(units)), true
}

func hasUTF16BOM(data []byte) bool {
	if len(data) < 2 {
		return false
	}
	if data[0] == 0xff && data[1] == 0xfe {
		return len(data) < 4 || data[2] != 0x00 || data[3] != 0x00
	}
	return data[0] == 0xfe && data[1] == 0xff
}

func decodeUTF16Pair(ctx context.Context, repoPath, attrSource, newPath string, newFromWorktree bool, oldBytes, newBytes []byte) (string, string, bool) {
	if len(oldBytes) == 0 && len(newBytes) == 0 {
		return "", "", false
	}

	// Git's clean filter stores working-tree-encoding files as UTF-8 in the
	// object database, so committed blobs must be detected strictly from their
	// stored bytes (BOM). Only consult working-tree-encoding for files read
	// directly from the working tree.
	var newEnc string
	if newFromWorktree && len(newBytes) > 0 && !hasUTF16BOM(newBytes) && newPath != "" {
		newEnc = queryWorkingTreeEncoding(ctx, repoPath, attrSource, newPath)
	}

	oldText, oldUTF16 := decodeUTF16(oldBytes, "")
	newText, newUTF16 := decodeUTF16(newBytes, newEnc)
	anyUTF16 := (len(oldBytes) > 0 && oldUTF16) || (len(newBytes) > 0 && newUTF16)
	if !anyUTF16 {
		return "", "", false
	}
	// Allow a UTF-8 <-> UTF-16 transition when the other side is valid UTF-8
	// without NUL bytes; reject real non-text binaries.
	if len(oldBytes) > 0 && !oldUTF16 {
		if bytes.IndexByte(oldBytes, 0) >= 0 || !utf8.Valid(oldBytes) {
			return "", "", false
		}
		oldText = string(oldBytes)
	}
	if len(newBytes) > 0 && !newUTF16 {
		if bytes.IndexByte(newBytes, 0) >= 0 || !utf8.Valid(newBytes) {
			return "", "", false
		}
		newText = string(newBytes)
	}
	return oldText, newText, true
}

func isUTF16DecodedBlobPair(ctx context.Context, repoPath, oldOID, newOID string) bool {
	var oldBytes, newBytes []byte
	var err error
	if !isZeroGitOID(oldOID) {
		oldBytes, err = ReadBlob(ctx, repoPath, oldOID)
		if err != nil {
			return false
		}
	}
	if !isZeroGitOID(newOID) {
		newBytes, err = ReadBlob(ctx, repoPath, newOID)
		if err != nil {
			return false
		}
	}
	_, _, ok := decodeUTF16Pair(ctx, repoPath, "", "", false, oldBytes, newBytes)
	return ok
}

func hasUTF16TextMarkers(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0 ||
		bytes.Contains(data, []byte{0xff, 0xfe}) ||
		bytes.Contains(data, []byte{0xfe, 0xff})
}

// expandUTF16BinaryDiffs replaces binary diff markers and raw NUL-containing
// text hunks (for example from diff.<driver>.binary=false) with readable UTF-8
// unified diff hunks when the compared files decode as UTF-16. Committed blobs
// are detected strictly from their stored bytes (BOM), while files read straight
// from the working tree may also use working-tree-encoding. Non-UTF-16 files
// remain unchanged.
func expandUTF16BinaryDiffs(ctx context.Context, repoPath, attrSource string, allowWorktree bool, diffOut []byte) []byte {
	if !bytes.Contains(diffOut, []byte("Binary files ")) && !hasUTF16TextMarkers(diffOut) {
		return diffOut
	}

	sections := splitDiffSections(diffOut)
	var out bytes.Buffer
	out.Grow(len(diffOut))
	for _, sec := range sections {
		if expanded, ok := expandUTF16BinarySection(ctx, repoPath, attrSource, allowWorktree, sec); ok {
			out.Write(expanded)
		} else {
			out.Write(sec)
		}
	}
	return out.Bytes()
}

func splitDiffSections(diffOut []byte) [][]byte {
	marker := []byte("\ndiff --git ")
	var sections [][]byte
	start := 0
	for {
		idx := bytes.Index(diffOut[start:], marker)
		if idx < 0 {
			sections = append(sections, diffOut[start:])
			break
		}
		end := start + idx + 1 // keep trailing newline with previous section
		sections = append(sections, diffOut[start:end])
		start = end
	}
	return sections
}

func expandUTF16BinarySection(ctx context.Context, repoPath, attrSource string, allowWorktree bool, sec []byte) ([]byte, bool) {
	lines := strings.Split(string(sec), "\n")
	bodyStart := -1
	var isBinary bool
	var oldPath, newPath, oldOID, newOID string
	var isNew, isDeleted bool

	offset := 0
	for i, line := range lines {
		switch {
		case i == 0 && strings.HasPrefix(line, "diff --git "):
			oldPath, newPath = parseDiffGitPaths(line)
		case strings.HasPrefix(line, "rename from "):
			oldPath = unquoteGitPath(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			newPath = unquoteGitPath(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "copy from "):
			oldPath = unquoteGitPath(strings.TrimPrefix(line, "copy from "))
		case strings.HasPrefix(line, "copy to "):
			newPath = unquoteGitPath(strings.TrimPrefix(line, "copy to "))
		case strings.HasPrefix(line, "new file mode "):
			isNew = true
		case strings.HasPrefix(line, "deleted file mode "):
			isDeleted = true
		case strings.HasPrefix(line, "index "):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				oldOID, newOID, _ = strings.Cut(fields[1], "..")
			}
		case strings.HasPrefix(line, "--- "):
			bodyStart = offset
			if line == "--- /dev/null" {
				isNew = true
			}
			if i+1 < len(lines) && lines[i+1] == "+++ /dev/null" {
				isDeleted = true
			}
		case strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ"):
			bodyStart = offset
			isBinary = true
			if strings.HasPrefix(line, "Binary files /dev/null ") {
				isNew = true
			}
			if strings.HasSuffix(line, " and /dev/null differ") {
				isDeleted = true
			}
		}
		if bodyStart >= 0 {
			break
		}
		offset += len(line) + 1
	}
	if bodyStart < 0 || (oldPath == "" && newPath == "") {
		return nil, false
	}
	if !isBinary && !hasUTF16TextMarkers(sec[bodyStart:]) {
		return nil, false
	}

	var oldBytes, newBytes []byte
	var newFromWorktree bool
	var err error
	if !isNew && !isZeroGitOID(oldOID) {
		oldBytes, err = ReadBlob(ctx, repoPath, oldOID)
		if err != nil {
			return nil, false
		}
	}
	if !isDeleted {
		if !isZeroGitOID(newOID) {
			newBytes, err = ReadBlob(ctx, repoPath, newOID)
		}
		if (isZeroGitOID(newOID) || err != nil) && allowWorktree && newPath != "" {
			// Working-tree diffs print a computed blob OID without writing the
			// file into the object database, so fall back to the working tree.
			newBytes, err = readRepoRegularFile(repoPath, newPath)
			newFromWorktree = err == nil
		}
		if err != nil {
			return nil, false
		}
	}
	oldText, newText, ok := decodeUTF16Pair(ctx, repoPath, attrSource, newPath, newFromWorktree, oldBytes, newBytes)
	if !ok {
		return nil, false
	}
	if oldText == newText {
		var b strings.Builder
		b.Write(sec[:bodyStart])
		b.WriteString("Encoding or BOM changed (decoded UTF-16 text is identical)\n")
		return []byte(b.String()), true
	}

	hunks, err := diffDecodedText(ctx, oldText, newText)
	if err != nil || len(hunks) == 0 {
		return nil, false
	}

	oldHeader := "--- /dev/null"
	if !isNew {
		oldHeader = "--- " + formatDiffHeaderPath("a/", oldPath)
	}
	newHeader := "+++ /dev/null"
	if !isDeleted {
		newHeader = "+++ " + formatDiffHeaderPath("b/", newPath)
	}

	var b strings.Builder
	b.Write(sec[:bodyStart])
	b.WriteString(oldHeader)
	b.WriteByte('\n')
	b.WriteString(newHeader)
	b.WriteByte('\n')
	b.WriteString(hunks)
	if !strings.HasSuffix(hunks, "\n") {
		b.WriteByte('\n')
	}
	return []byte(b.String()), true
}

func isZeroGitOID(oid string) bool {
	if oid == "" {
		return true
	}
	for i := range len(oid) {
		if oid[i] != '0' {
			return false
		}
	}
	return true
}

func readRepoRegularFile(repoPath, relPath string) ([]byte, error) {
	clean := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, os.ErrPermission
	}
	root, err := os.OpenRoot(repoPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(clean)
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return root.ReadFile(clean)
}

func queryWorkingTreeEncoding(ctx context.Context, repoPath, attrSource, relPath string) string {
	args := []string{"check-attr"}
	if attrSource != "" {
		args = append(args, "--source="+attrSource)
	}
	args = append(args, "working-tree-encoding", "--", relPath)
	cmd := newGitCmdContext(ctx, args...)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	const marker = ": working-tree-encoding: "
	_, after, ok := strings.CutLast(line, marker)
	if !ok {
		return ""
	}
	val := strings.TrimSpace(after)
	if val == "" || val == "unspecified" || val == "unset" || val == "set" {
		return ""
	}
	return val
}

func diffDecodedText(ctx context.Context, oldText, newText string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "roborev-utf16-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	oldFile := filepath.Join(tmpDir, "old")
	newFile := filepath.Join(tmpDir, "new")
	if err := os.WriteFile(oldFile, []byte(oldText), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(newFile, []byte(newText), 0o600); err != nil {
		return "", err
	}

	cmd := newGitCmdContext(ctx, "diff", "--no-index", "--no-ext-diff", "--no-color", "--no-textconv", "--", oldFile, newFile)
	cmd.Dir = tmpDir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return "", err
		}
	}
	s := string(out)
	idx := strings.Index(s, "\n@@ ")
	if idx < 0 {
		if strings.HasPrefix(s, "@@ ") {
			return s, nil
		}
		return "", nil
	}
	return s[idx+1:], nil
}

func parseDiffGitPaths(line string) (oldPath, newPath string) {
	rest, ok := strings.CutPrefix(line, "diff --git ")
	if !ok {
		return "", ""
	}
	left, right, ok := splitTwoGitPaths(rest)
	if !ok {
		return "", ""
	}
	oldPath = strings.TrimPrefix(unquoteGitPath(left), "a/")
	newPath = strings.TrimPrefix(unquoteGitPath(right), "b/")
	return oldPath, newPath
}

func splitTwoGitPaths(s string) (left, right string, ok bool) {
	if strings.HasPrefix(s, `"`) {
		end := findClosingQuote(s)
		if end < 0 || end+2 > len(s) || s[end+1] != ' ' {
			return "", "", false
		}
		return s[:end+1], s[end+2:], true
	}
	if idx := strings.Index(s, " b/"); idx >= 0 {
		return s[:idx], s[idx+1:], true
	}
	if idx := strings.Index(s, ` "b/`); idx >= 0 {
		return s[:idx], s[idx+1:], true
	}
	l, r, found := strings.Cut(s, " ")
	return l, r, found
}

func findClosingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func unquoteGitPath(p string) string {
	if !strings.HasPrefix(p, `"`) || !strings.HasSuffix(p, `"`) {
		return p
	}
	if u, err := strconv.Unquote(p); err == nil {
		return u
	}
	return p
}

func formatDiffHeaderPath(prefix, relPath string) string {
	full := prefix + relPath
	if strings.ContainsAny(full, "\t\n\r\"\\") {
		return strconv.Quote(full)
	}
	return full
}
