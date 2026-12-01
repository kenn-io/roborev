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
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestKataCommandsThroughRoot(t *testing.T) {
	var method, query, body, mode string
	backlinks := []string{ // In-issue replies are shown once unless their target was edited.
		`{"kind":"reply","uid":"reply-3","handle":"c:three","issue_uid":"issue-uid","issue_short_id":"abc1","project_uid":"project-uid","created_at":"2026-01-01T00:00:00Z","author":"sam","body":"plain"}`,
		`{"kind":"reply","uid":"elsewhere","handle":"rem1:remote","issue_uid":"other-issue","issue_short_id":"rem1","project_uid":"project-uid","created_at":"2026-01-03T00:00:00Z","author":"native\u001b[2J-reviewer","body":"outside\u001b[2J evidence"}`,
		`{"kind":"reply","uid":"reply-2","handle":"c:two","target_edited":true}`,
	}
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
		response := `{"project":"canonical\u001b[2J","review_uuid":"synthetic","document_hash":"hash","state":"partial\u001b[2J","expired":false,"issue_uid":"issue-uid\r","issue_short_id":"abc1\u001b[2J","destination_id":"destination\u001b[2J","roots":[{"position":0,"state":"complete\u001b[2J","comment":{"uid":"root-uid\u001b[2J","handle":"c:root\u001b[2J","body":"root text\n\tdetail\u001b[2J","author":"alice\u001b]0;owned\u0007"}},{"position":1,"end_position":2,"state":"complete"}],"comments":[{"uid":"reply-uid","reply_kind":"confirm\u001b[2J","edited_at":"2026-01-01T00:00:00Z","handle":"c:reply\u001b[2J","body":"full reply\n\tsecond line\u001b[2J\u0000","author":"bob\u001b[2J","teammate":"reviewer\u001b[2J","reply_to_uid":"root-uid\u001b[2J"},{"uid":"reply-2","handle":"c:two","body":"disagree","author":"eve","reply_kind":"refute","reply_to_uid":"root-uid"},{"uid":"reply-3","handle":"c:three","body":"plain","author":"sam","reply_to_uid":"root-uid"},{"uid":"note-uid","handle":"c:note","body":"issue\u001b[2J note","author":"dana","teammate":"lead","edited_at":"2026-01-02T00:00:00Z"}]}`
		root := `{"uid":"root-uid\u001b[2J","body":"root text\n\tdetail","author":"alice","backlinks":[` + strings.Join(backlinks, ",") + `],"backlinks_truncated":true}`
		response = strings.Replace(response, `"comments":[`, `"comments":[`+root+",", 1)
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
		rootAuthor := "author: alice"
		if tc.mode == "teammate" {
			rootAuthor += "; teammate: team"
		}
		assert.Contains(t, output.String(), "("+rootAuthor+"; UID: root-uid):\nroot text\n\tdetail\nFindings 2-3: complete\nBacklink for root-uid: rem1:remote (elsewhere; reply); author: native-reviewer; issue: rem1; issue UID: other-issue; project UID: project-uid; created: 2026-01-03T00:00:00Z:\noutside evidence\nBacklink for root-uid: c:two (reply-2; reply); target edited: true\nBacklinks truncated for root-uid\n")
		assert.Contains(t, output.String(), "Reply c:reply (reply-uid; confirm) by bob to root-uid (reviewer) [edited]:\nfull reply\n\tsecond line")
		assert.Contains(t, output.String(), "Reply c:two (reply-2; refute) by eve to root-uid:\ndisagree")
		assert.Contains(t, output.String(), "Reply c:three (reply-3) by sam to root-uid:\nplain")
		assert.NotContains(t, output.String(), "Backlink for root-uid: c:three")
		assert.Contains(t, output.String(), "Comment c:note (note-uid) by dana (lead) [edited]:\nissue note\n")
		assert.Equal(t, 1, strings.Count(output.String(), "root text"))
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

func TestKataPublicationDetailedErrorsPreserveHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name, verb, body, detail string
		status                   int
	}{
		{"show without body status", "show", `{"detail":"authentication\u001b[2J required"}`, "authentication required", http.StatusUnauthorized},
		{"show with conflicting body status", "show", `{"status":401,"detail":"access\u001b[2J denied"}`, "access denied", http.StatusForbidden},
		{"create with conflicting body status", "create", `{"status":401,"detail":"publication\u001b[2J failed"}`, "publication failed", http.StatusConflict},
		{"create with control-only detail", "create", `{"status":401,"detail":"\u001b[2J\u0000\r\n\t"}`, "daemon returned HTTP 409 (Conflict) without error detail", http.StatusConflict},
		{"show with blank detail", "show", `{"status":403,"detail":" \u001b[2J "}`, "daemon returned HTTP 401 (Unauthorized) without error detail", http.StatusUnauthorized},
		{"create with empty detail", "create", `{"detail":""}`, "daemon returned HTTP 409 (Conflict) without error detail", http.StatusConflict},
		{"show structured not found", "show", `{"status":404,"detail":"publication not found"}`, "publication not found", http.StatusNotFound},
		{"show structured not found with control-only detail", "show", `{"status":401,"detail":"\u001b[2J"}`, "daemon returned HTTP 404 (Not Found) without error detail", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/ping" {
					fmt.Fprint(w, `{"ok":true,"service":"roborev","version":"test"}`)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
			t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint })
			root := newRootCmd()
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetArgs([]string{"--server", server.URL, "kata", tc.verb, "42"})
			err := root.Execute()
			require.Error(t, err)
			assert.Equal("Kata publication: "+tc.detail, err.Error())
			var status interface{ StatusCode() int }
			require.ErrorAs(t, err, &status)
			assert.Equal(tc.status, status.StatusCode())
			var problem generated.ErrorModel
			require.ErrorAs(t, err, &problem)
			var original generated.ErrorModel
			require.NoError(t, json.Unmarshal([]byte(tc.body), &original))
			assert.Equal(original, problem)
		})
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
	var posted, selectedProject, prePostOutput atomic.Value
	var commentsComplete, targetMissing atomic.Bool
	var output bytes.Buffer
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
			comments := []any{map[string]any{"uid": rootUID, "body": "body", "author": "service"}}
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": "issue-uid", "project": "other", "destination_id": "destination", "reply_teammate": "roborev", "generation": 3, "short_id": "abc1", "qualified_id": "other#abc1", "title": "issue", "body": "body", "status": "open", "labels": []string{}, "comments_complete": commentsComplete.Load(), "comments": comments})
		case "/api/kata/response":
			prePostOutput.Store(output.String())
			posts.Add(1)
			var data map[string]any
			_ = json.NewDecoder(r.Body).Decode(&data)
			posted.Store(data)
			if targetMissing.Load() {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": http.StatusNotFound, "detail": "Kata comment_not_found: synthetic \x1b[2Jproducer error"})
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
	for _, r := range []rune{'\u202e', '\u2028', '\u2029'} {
		assert.Equal(t, "ab", sanitizeKataSingleLine("a"+string(r)+"b"))
	}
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
	targetMissing.Store(true)
	err := execute(&output, args...)
	require.ErrorContains(t, err, "comment_not_found")
	require.ErrorContains(t, err, "synthetic producer error")
	assert.NotContains(t, err.Error(), "\x1b")
	targetMissing.Store(false)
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
		{name: "control with typographic quotation marks", value: "line\nit’s ‚‛", want: `('line'+[string][char]10+'it’’s ‚‚‛‛')`},
		{name: "injection after low single quotation marks", value: "hostile ‚path‛; Write-Output injected; #", want: `'hostile ‚‚path‛‛; Write-Output injected; #'`},
		{name: "injection after typographic apostrophe", value: "hostile ’; Write-Output injected; #", want: `'hostile ’’; Write-Output injected; #'`},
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
	type powerShell struct{ name, binary string }
	var engines []powerShell
	for _, candidate := range []powerShell{
		{name: "Windows PowerShell", binary: "powershell"},
		{name: "PowerShell", binary: "pwsh"},
	} {
		binary, err := exec.LookPath(candidate.binary)
		if err != nil {
			continue
		}
		engines = append(engines, powerShell{name: candidate.name, binary: binary})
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
	}
}
