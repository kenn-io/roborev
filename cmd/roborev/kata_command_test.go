package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestKataCommandsThroughRoot(t *testing.T) {
	var method, query, body, mode string
	// Kata v0.24.0's commentref.Project retains 50 backlinks per kind when truncating.
	backlinks := []string{
		`{"kind":"confirm","uid":"reply-uid","handle":"c:reply","issue_uid":"issue-uid","issue_short_id":"abc1","project_uid":"project-uid","created_at":"2026-01-01T00:00:00Z","author":"bob","body":"full reply"}`,
		`{"kind":"refute","uid":"reply-2","handle":"c:two","issue_uid":"issue-uid","issue_short_id":"abc1","project_uid":"project-uid","created_at":"2026-01-01T00:00:00Z","author":"eve","body":"disagree"}`,
		`{"kind":"reply","uid":"reply-3","handle":"c:three","issue_uid":"issue-uid","issue_short_id":"abc1","project_uid":"project-uid","created_at":"2026-01-01T00:00:00Z","author":"sam","body":"plain"}`,
	}
	for i := range 48 {
		backlinks = append(backlinks, fmt.Sprintf(`{"kind":"reply","uid":"01AAAAAAAAAAAAAAAAAA%06d","handle":"rem1:%06d","issue_uid":"other-issue","issue_short_id":"rem1","project_uid":"project-uid","created_at":"2026-01-02T00:00:00Z","author":"native-reviewer","body":"Earlier evidence"}`, i, i))
	}
	backlinks = append(backlinks, `{"kind":"reply","uid":"elsewhere","handle":"rem1:remote","issue_uid":"other-issue","issue_short_id":"rem1","project_uid":"project-uid","created_at":"2026-01-03T00:00:00Z","author":"native\u001b[2J-reviewer","body":"outside\u001b[2J evidence"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/ping" {
			fmt.Fprint(w, `{"ok":true,"service":"roborev","version":"test"}`)
			return
		}
		method, query = r.Method, r.URL.RawQuery
		if r.Method == http.MethodPost {
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			body = buf.String()
		}
		response := `{"project":"canonical\u001b[2J","review_uuid":"synthetic","document_hash":"hash","state":"partial\u001b[2J","expired":false,"issue_uid":"issue-uid\r","issue_short_id":"abc1\u001b[2J","destination_id":"destination\u001b[2J","roots":[{"position":0,"state":"complete\u001b[2J","comment":{"uid":"root-uid\u001b[2J","handle":"c:root\u001b[2J","body":"root text\n\tdetail\u001b[2J","author":"alice\u001b]0;owned\u0007"}},{"position":1,"end_position":2,"state":"complete"}],"comments":[{"uid":"reply-uid","reply_kind":"confirm\u001b[2J","edited_at":"2026-01-01T00:00:00Z","handle":"c:reply\u001b[2J","body":"full reply\n\tsecond line\u001b[2J\u0000","author":"bob\u001b[2J","teammate":"reviewer\u001b[2J","reply_to_uid":"root-uid\u001b[2J"},{"uid":"reply-2","handle":"c:two","body":"disagree","author":"eve","reply_kind":"refute","reply_to_uid":"root-uid"},{"uid":"reply-3","handle":"c:three","body":"plain","author":"sam","reply_to_uid":"root-uid"}]}`
		if r.Method == http.MethodGet && mode == "" {
			response = strings.Replace(response, `"uid":"reply-3","handle":`, `"uid":"reply-3","reply_kind":"reply","handle":`, 1)
			root := `{"uid":"root-uid","body":"root text\n\tdetail","author":"alice","backlinks":[` + strings.Join(backlinks, ",") + `],"backlinks_truncated":true}`
			response = strings.Replace(response, `"comments":[`, `"comments":[`+root+",", 1)
		}
		if mode == "teammate" {
			response = strings.Replace(response, `"author":"alice`, `"teammate":"team\u001b[2J","author":"alice`, 1)
		}
		if r.Method == http.MethodPost {
			response = strings.Replace(response, `canonical\u001b[2J`, `other-project\u001b[2J`, 1)
		}
		switch mode {
		case "legacy":
			response = strings.Replace(response, `"project":"canonical\u001b[2J",`, "", 1)
		case "no-short":
			response = strings.Replace(response, `"issue_short_id":"abc1\u001b[2J",`, "", 1)
		}
		fmt.Fprint(w, response)
	}))
	defer server.Close()
	oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
	t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint })
	for _, tc := range []struct {
		args    []string
		method  string
		mode    string
		issue   string
		project string
	}{
		{[]string{"kata", "show", "42"}, http.MethodGet, "", "canonical#abc1 (issue-uid)", "canonical"},
		{[]string{"kata", "create", "42", "--findings", "comments"}, http.MethodPost, "", "other-project#abc1 (issue-uid)", "other-project"},
		{[]string{"kata", "show", "42"}, http.MethodGet, "legacy", "abc1 (issue-uid)", ""},
		{[]string{"kata", "show", "42"}, http.MethodGet, "no-short", "issue-uid", "canonical"},
		{[]string{"kata", "show", "42"}, http.MethodGet, "teammate", "canonical#abc1 (issue-uid)", "canonical"},
	} {
		mode = tc.mode
		root := newRootCmd()
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetErr(&output)
		root.SetArgs(append([]string{"--server", server.URL}, tc.args...))
		require.NoError(t, root.Execute())
		assert.Equal(t, tc.method, method)
		assert.Contains(t, output.String(), "Status: partial")
		assert.Contains(t, output.String(), "Finding 1: complete c:root")
		assert.Contains(t, output.String(), "Issue: "+tc.issue+"\n")
		if tc.project != "" {
			assert.Contains(t, output.String(), "Project: "+tc.project+"\n")
		} else {
			assert.NotContains(t, output.String(), "Project:")
		}
		assert.Contains(t, output.String(), "Destination: destination")
		switch {
		case tc.mode == "teammate":
			assert.Contains(t, output.String(), "(author: alice; teammate: team; UID: root-uid):\nroot text\n\tdetail\nFindings 2-3: complete\nReply ")
		case tc.method == http.MethodGet && tc.mode == "":
			assert.Contains(t, output.String(), "(author: alice; UID: root-uid):\nroot text\n\tdetail\nFindings 2-3: complete\nBacklink for root-uid: rem1:000000 (01AAAAAAAAAAAAAAAAAA000000; reply); author: native-reviewer; issue: rem1; issue UID: other-issue; project UID: project-uid; created: 2026-01-02T00:00:00Z:\nEarlier evidence\n")
		default:
			assert.Contains(t, output.String(), "(author: alice; UID: root-uid):\nroot text\n\tdetail\nFindings 2-3: complete\nReply ")
		}
		assert.Contains(t, output.String(), "Reply c:reply (reply-uid; confirm) by bob to root-uid (reviewer) [edited]:\nfull reply\n\tsecond line")
		assert.Contains(t, output.String(), "Reply c:two (reply-2; refute) by eve to root-uid:\ndisagree")
		if tc.method == http.MethodGet && tc.mode == "" {
			assert.Contains(t, output.String(), "Reply c:three (reply-3; reply) by sam to root-uid:\nplain")
			assert.Contains(t, output.String(), "Backlink for root-uid: rem1:remote (elsewhere; reply); author: native-reviewer; issue: rem1; issue UID: other-issue; project UID: project-uid; created: 2026-01-03T00:00:00Z:\noutside evidence\nBacklinks truncated for root-uid\n")
			assert.NotContains(t, output.String(), "Backlink for root-uid: c:reply")
			assert.NotContains(t, output.String(), "Backlink for root-uid: c:two")
			assert.NotContains(t, output.String(), "Backlink for root-uid: c:three")
		} else {
			assert.Contains(t, output.String(), "Reply c:three (reply-3) by sam to root-uid:\nplain")
		}
		assert.NotContains(t, output.String(), "\x1b")
		assert.NotContains(t, output.String(), "\r")
		assert.NotContains(t, output.String(), "\x00")
		if tc.method == http.MethodGet {
			assert.Contains(t, query, "job_id=42")
		} else {
			assert.Contains(t, body, `"findings":"comments"`)
		}
	}
}

func TestKataRemoteCommandsRejectedThroughRoot(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.test'\n"), 0o600))
	oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
	t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint })
	for _, verb := range []string{"show", "create", "comment"} {
		root := newRootCmd()
		root.SetArgs([]string{"--server", "https://reviews.example.test", "kata", verb, "42"})
		require.ErrorContains(t, root.Execute(), "other commands require a local daemon")
	}
}

type shortKataWriter struct{}

func (shortKataWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

type failingKataWriter struct{}

func (failingKataWriter) Write([]byte) (int, error) { return 0, errors.New("output unavailable") }

func TestKataCommentPrintsRetryBeforePosting(t *testing.T) {
	review := "11111111-1111-4111-8111-111111111111"
	rootUID := "01AAAAAAAAAAAAAAAAAAABC123"
	var posts atomic.Int64
	var posted, selectedProject, producerError, prePostOutput, commentUIDs atomic.Value
	var commentsComplete atomic.Bool
	var output bytes.Buffer
	producerError.Store("")
	commentUIDs.Store([]string{rootUID})
	commentsComplete.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/ping":
			fmt.Fprint(w, `{"ok":true,"service":"roborev","version":"test"}`)
		case "/api/kata/publication":
			fmt.Fprintf(w, `{"review_uuid":%q,"document_hash":%q,"state":"complete","expired":false,"issue_uid":"issue-uid","issue_short_id":"abc1","project":"other","destination_id":"destination","roots":[{"position":0,"state":"complete","comment":{"uid":%q,"body":"root","author":"service"}}],"comments":[]}`, review, strings.Repeat("a", 64), rootUID)
		case "/api/kata/issue":
			selectedProject.Store(r.URL.Query().Get("project"))
			var comments []any
			for _, uid := range commentUIDs.Load().([]string) {
				comments = append(comments, map[string]any{"uid": uid, "body": "body", "author": "service"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": "issue-uid", "project": "other", "destination_id": "destination", "reply_teammate": "roborev", "generation": 3, "short_id": "abc1", "qualified_id": "other#abc1", "title": "issue", "body": "body", "status": "open", "labels": []string{}, "comments_complete": commentsComplete.Load(), "comments": comments})
		case "/api/kata/response":
			prePostOutput.Store(output.String())
			posts.Add(1)
			var data map[string]any
			_ = json.NewDecoder(r.Body).Decode(&data)
			posted.Store(data)
			if code := producerError.Load().(string); code != "" {
				status := http.StatusConflict
				switch code {
				case "validation":
					status = http.StatusBadRequest
				case "comment_not_found":
					status = http.StatusNotFound
				}
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "detail": "Kata " + code + ": synthetic \x1b[2Jproducer error"})
				return
			}
			fmt.Fprint(w, `{"uid":"reply\u001b[2J-uid","author":"actual\u001b[2J-author","teammate":"ro\u001b[2Jborev","changed":false,"body":"edited\u001b[2J evidence\r\n\tsecond\u0000 line","edited_at":"2026-01-02T03:04:05Z"}`)
		}
	}))
	defer server.Close()
	oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
	t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint })
	execute := func(out io.Writer, args ...string) error {
		root := newRootCmd()
		root.SetOut(out)
		root.SetErr(&output)
		root.SetArgs(args)
		return root.Execute()
	}
	key, body := "Case-'Key", "It's evidence\n\twith 'quotes'\n\n"
	args := []string{"--server", server.URL, "kata", "comment", "issue-uid", "--project", "other", "--destination-id", "destination", "--reply", rootUID, "--idempotency-key", key, "-m", body}
	staleArgs := append([]string(nil), args...)
	staleArgs[8] = "changed-destination"
	require.ErrorContains(t, execute(&output, staleArgs...), "destination changed")
	assert.Zero(t, posts.Load())
	emptyArgs := append([]string(nil), args...)
	emptyArgs[8] = ""
	require.ErrorContains(t, execute(&output, emptyArgs...), "destination-id must not be empty")
	assert.Zero(t, posts.Load())
	require.ErrorContains(t, execute(&output, append(append([]string(nil), args...), "--expected-teammate", "old-teammate")...), "teammate changed")
	assert.Zero(t, posts.Load())
	for _, writer := range []io.Writer{shortKataWriter{}, failingKataWriter{}} {
		require.ErrorContains(t, execute(writer, args...), "write retry instructions")
		assert.Zero(t, posts.Load())
	}
	output.Reset()
	require.NoError(t, execute(&output, args...))
	assert.Equal(t, int64(1), posts.Load())
	assert.Equal(t, "other", selectedProject.Load())
	assert.Contains(t, output.String(), "roborev --server '"+strings.TrimPrefix(server.URL, "http://")+"'")
	assert.Contains(t, output.String(), "Comment: reply-uid")
	assert.Contains(t, output.String(), "Author: actual-author")
	assert.Contains(t, output.String(), "Teammate: roborev")
	assert.Contains(t, output.String(), "--expected-teammate ")
	assert.Contains(t, output.String(), "Current body (edited):\nedited evidence\n\tsecond line")
	assert.NotContains(t, output.String(), "\x1b")
	assert.NotContains(t, output.String(), "\r")
	assert.NotContains(t, output.String(), "\x00")
	instructions, ok := prePostOutput.Load().(string)
	require.True(t, ok)
	_, retry, ok := strings.Cut(instructions, "Retry: ")
	require.True(t, ok)
	if runtime.GOOS == "windows" {
		assert.Contains(t, retry, "[char]10")
		assert.Contains(t, retry, "[char]9")
	} else {
		// Execute only a shell printf function to verify the pasted argument tuple.
		command := "roborev_arg_0=outer; roborev() { printf '%s\\0' \"$@\"; }; " + strings.TrimSpace(retry) + "; printf '%s\\0' \"$roborev_arg_0\""
		got, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).Output()
		require.NoError(t, err)
		assert.Equal(t, []string{"--server", strings.TrimPrefix(server.URL, "http://"), "kata", "comment", "issue-uid", "--project", "other", "--destination-id", "destination", "--expected-teammate", "roborev", "--reply", rootUID, "--idempotency-key", key, "-m", body, "outer", ""}, strings.Split(string(got), "\x00"))
	}
	payload, ok := posted.Load().(map[string]any)
	require.True(t, ok)
	assert.Equal(t, rootUID, payload["target_uid"])
	assert.Equal(t, "other", payload["project"])
	assert.Equal(t, "destination", payload["destination_id"])
	assert.Equal(t, body, payload["body"])
	assert.Equal(t, key, payload["idempotency_key"])
	assert.Equal(t, "roborev", payload["teammate"])
	producerError.Store("comment_not_found")
	err := execute(&output, args...)
	require.ErrorContains(t, err, "comment_not_found")
	require.ErrorContains(t, err, "synthetic producer error")
	assert.NotContains(t, err.Error(), "\x1b")
	producerError.Store("")
	commentsComplete.Store(false)
	before := posts.Load()
	require.ErrorContains(t, execute(&output, args...), "complete publication")
	assert.Equal(t, before, posts.Load())
}

func TestKataRetryEscapeShellArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	values := []string{"ordinary 'quoted' text", "producer\x1b[2J\rvalue", "trailing\n\n", "first\nsecond\n", "quote ' and \\ with\ncontrol", "bidi\u202evalue", "line\u2028separator", "paragraph\u2029separator"}
	var assignments, escaped []string
	for _, value := range values {
		escaped = append(escaped, kataRetryEscape(value, &assignments))
	}
	command := strings.Join(assignments, "; ") + "; printf '%s\\0' " + strings.Join(escaped, " ")
	assert.NotContains(t, command, "\x1b")
	assert.NotContains(t, command, "\n")
	for _, r := range []rune{'\u202e', '\u2028', '\u2029'} {
		assert.NotContains(t, command, string(r))
		assert.Equal(t, "ab", sanitizeKataSingleLine("a"+string(r)+"b"))
	}
	shells := []string{"/bin/sh"}
	if dash, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, dash)
	}
	for _, shell := range shells {
		got, err := exec.CommandContext(t.Context(), shell, "-c", command).Output()
		require.NoError(t, err)
		assert.Equal(t, append(values, ""), strings.Split(string(got), "\x00"), shell)
	}
}

func TestKataRetryEscapePowerShellArguments(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "plain", value: "ordinary 'quoted' text", want: `'ordinary ''quoted'' text'`},
		{name: "embedded double quotes", value: `ordinary "quoted" text`, want: `'ordinary \"quoted\" text'`},
		{name: "typographic apostrophes", value: "ordinary ‘quoted’ text", want: `'ordinary ‘‘quoted’’ text'`},
		{name: "low single quotation marks", value: "ordinary ‚quoted‛ text", want: `'ordinary ‚‚quoted‛‛ text'`},
		{name: "control", value: "line\nit's", want: `('line'+[string][char]10+'it''s')`},
		{name: "control with typographic apostrophe", value: "line\nit’s", want: `('line'+[string][char]10+'it’’s')`},
		{name: "control with low single quotation marks", value: "line\nit‚‛s", want: `('line'+[string][char]10+'it‚‚‛‛s')`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var assignments []string
			assert.Equal(t, tt.want, kataRetryEscapeForOS(tt.value, &assignments, true))
			assert.Empty(t, assignments)
		})
	}
}

func TestKataRetryEscapePowerShellNativeArgumentRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("exercises Windows PowerShell native argument passing")
	}
	engines := []struct {
		name   string
		binary string
		modern bool
	}{}
	for _, engine := range []struct {
		name   string
		binary string
		modern bool
	}{
		{name: "Windows PowerShell", binary: "powershell"},
		{name: "PowerShell", binary: "pwsh", modern: true},
	} {
		binary, err := exec.LookPath(engine.binary)
		if err != nil {
			continue
		}
		engines = append(engines, struct {
			name   string
			binary string
			modern bool
		}{name: engine.name, binary: binary, modern: engine.modern})
	}
	if len(engines) == 0 {
		t.Skip("PowerShell is not installed")
	}

	values := []string{`ordinary "quoted" text`, `path C:\quoted\value`, `backslash before quote \"`}
	var escaped []string
	var assignments []string
	for _, value := range values {
		escaped = append(escaped, kataRetryEscapeForOS(value, &assignments, true))
	}
	receiverSource := filepath.Join(t.TempDir(), "receiver.go")
	receiver := filepath.Join(t.TempDir(), "receiver.exe")
	require.NoError(t, os.WriteFile(receiverSource, []byte(`package main

import (
	"errors"
	"encoding/json"
	"os"
)

func main() {
	_ = json.NewEncoder(os.Stdout).Encode(os.Args[1:])
}
`), 0o600))
	build := exec.CommandContext(t.Context(), "go", "build", "-o", receiver, receiverSource)
	buildOutput, err := build.CombinedOutput()
	require.NoError(t, err, "build native argument receiver: %s", buildOutput)
	receiver = kataRetryShellEscape(receiver, true)
	command := "& " + receiver + " " + strings.Join(escaped, " ")
	run := func(t *testing.T, powershell, script string) []string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), powershell, "-NoProfile", "-NonInteractive", "-Command", script)
		got, err := cmd.CombinedOutput()
		require.NoError(t, err, "PowerShell output: %s", got)
		var args []string
		require.NoError(t, json.Unmarshal(got, &args))
		return args
	}
	for _, engine := range engines {
		t.Run(engine.name+"/compatibility-prefix", func(t *testing.T) {
			got := run(t, engine.binary, kataRetryPowerShellModePrefix(command, true))
			assert.Equal(t, values, got)
		})
		if !engine.modern {
			continue
		}
		// PowerShell 7.3 introduced Standard native argument passing. Skip
		// older pwsh releases that accept the variable but do not implement it.
		t.Run("modern-without-compatibility-prefix", func(t *testing.T) {
			supported := exec.CommandContext(t.Context(), engine.binary, "-NoProfile", "-NonInteractive", "-Command", "if ($PSNativeCommandArgumentPassing -eq $null) { exit 42 }").Run()
			var exitErr *exec.ExitError
			if errors.As(supported, &exitErr) && exitErr.ExitCode() == 42 {
				t.Skip("PowerShell does not support Standard native argument passing")
			}
			require.NoError(t, supported, "probe Standard native argument passing")
			got := run(t, engine.binary, "$PSNativeCommandArgumentPassing = 'Standard'; "+command)
			assert.NotEqual(t, values, got, "removing the compatibility prefix must break Win32 escaping in Standard mode")
		})
	}
}

func TestKataRetryEscapePowerShellRoundTrip(t *testing.T) {
	powershell, err := exec.LookPath("powershell")
	if err != nil {
		powershell, err = exec.LookPath("pwsh")
	}
	if err != nil {
		t.Skip("PowerShell is not installed")
	}
	values := []string{
		"typographic ‘apostrophes’",
		"hostile ‚path‛; Write-Output injected; #",
		"hostile ’; Write-Output injected; #",
		"control\nwith ‚apostrophe‛",
	}
	var escaped []string
	var assignments []string
	for _, value := range values {
		escaped = append(escaped, kataRetryEscapeForOS(value, &assignments, true))
	}
	script := "$values = @(" + strings.Join(escaped, ",") + "); $out = [Console]::OpenStandardOutput(); foreach ($value in $values) { $bytes = [Text.Encoding]::UTF8.GetBytes($value + [char]0); $out.Write($bytes, 0, $bytes.Length) }"
	got, err := exec.CommandContext(t.Context(), powershell, "-NoProfile", "-NonInteractive", "-Command", script).Output()
	require.NoError(t, err)
	assert.Equal(t, append(values, ""), strings.Split(string(got), "\x00"))
}
