package jobs

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func mockCommentHandler(t *testing.T, receivedJobID *int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/comment" && r.Method == "POST" {
			var req struct {
				JobID int64 `json:"job_id"`
			}
			decoder := json.NewDecoder(r.Body)
			if err := decoder.Decode(&req); err != nil {
				assert.NoError(t, err, "failed to decode request body: %v", err)
				return
			}
			*receivedJobID = req.JobID
			w.WriteHeader(http.StatusCreated)
			if err := json.NewEncoder(w).Encode(storage.Response{ID: 1, JobID: receivedJobID}); err != nil {
				assert.NoError(t, err, "failed to encode response: %v", err)
			}
			return
		}
	}
}

func TestCommentEditor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "editor tools")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "editor")
	script := `#!/bin/sh
if [ "$#" -eq 1 ]; then
    echo plain > "$1"
else
    echo "$1" > "$2"
fi
`
	if runtime.GOOS == "windows" {
		path += ".cmd"
		script = `@echo off
if "%~2"=="" (
    >"%~1" echo plain
) else (
    >"%~2" echo %~1
)
`
	}
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	quoted := `"` + path + `"`
	for _, tc := range []struct {
		name, editor, visual, want string
	}{
		{"blank visual", quoted + " --wait", " \t ", "--wait"},
		{"padded editor path", " " + path + " ", "", "plain"},
		{"visual takes precedence", quoted + " --wait", " " + quoted + " --visual ", "--visual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EDITOR", tc.editor)
			t.Setenv("VISUAL", tc.visual)
			var body struct {
				Comment string `json:"comment"`
			}
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/comment" {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					w.WriteHeader(http.StatusCreated)
				}
			}))
			cmd := CommentCmd()
			cmd.SetArgs([]string{"--job", "42"})
			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.want, body.Comment)
		})
	}
}

func TestCommentClose(t *testing.T) {
	reviewUUID := uuid.New()
	for _, tc := range []struct {
		name, ref, wantErr         string
		noReview                   bool
		commentStatus, closeStatus int
		wantCalls                  []string
	}{
		{name: "closes after comment", ref: "42", wantCalls: []string{"review", "comment", "close"}},
		{name: "rejects SHA", ref: "abc123", wantErr: `--close requires a numeric review job ID, got "abc123"`},
		{name: "rejects zero", ref: "0", wantErr: "--close requires a positive job ID"},
		{name: "rejects negative", ref: "-1", wantErr: "--close requires a positive job ID"},
		{name: "no review", ref: "42", noReview: true, wantErr: "job 42 has no review to close", wantCalls: []string{"review"}},
		{name: "comment fails", ref: "42", commentStatus: http.StatusInternalServerError, wantErr: "failed to add comment", wantCalls: []string{"review", "comment"}},
		{name: "review changed before comment", ref: "42", commentStatus: http.StatusConflict, wantErr: "review for job 42 changed; neither the comment nor the close was applied", wantCalls: []string{"review", "comment"}},
		{name: "close fails", ref: "42", closeStatus: http.StatusInternalServerError, wantErr: "comment recorded on job 42 but close failed", wantCalls: []string{"review", "comment", "close"}},
		{name: "review changed before close", ref: "42", closeStatus: http.StatusConflict, wantErr: "comment recorded on job 42 but the review changed before close; the new review was left open", wantCalls: []string{"review", "comment", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					calls = append(calls, "review")
					assert.Equal(t, "42", r.URL.Query().Get("job_id"))
					if tc.noReview {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					assert.NoError(t, json.NewEncoder(w).Encode(storage.Review{JobID: 42, UUID: &reviewUUID}))
				case "/api/comment", "/api/review/close":
					var body struct {
						JobID              int64  `json:"job_id"`
						Comment            string `json:"comment"`
						Closed             bool   `json:"closed"`
						ExpectedReviewUUID string `json:"expected_review_uuid"`
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
						return
					}
					assert.Equal(t, int64(42), body.JobID)
					assert.Equal(t, reviewUUID.String(), body.ExpectedReviewUUID)
					if r.URL.Path == "/api/comment" {
						calls = append(calls, "comment")
						assert.Equal(t, "msg", body.Comment)
						if tc.commentStatus != 0 {
							w.WriteHeader(tc.commentStatus)
							return
						}
						w.WriteHeader(http.StatusCreated)
					} else {
						calls = append(calls, "close")
						assert.True(t, body.Closed)
						if tc.closeStatus != 0 {
							w.WriteHeader(tc.closeStatus)
						}
					}
				case "/api/telemetry/events":
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			cmd := CommentCmd()
			cmd.SetArgs([]string{"-m", "msg", "--close", "--", tc.ref})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			var err error
			stdout, _ := clitest.CaptureStdoutStderr(t, func() { err = cmd.Execute() })
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "Comment added successfully\nJob 42 closed\n", stdout)
			}
			if tc.closeStatus != 0 {
				assert.Contains(t, stdout, "Comment added successfully")
				assert.NotContains(t, stdout, "Job 42 closed")
			}
			clitest.DrainCLIReports()
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestCommentJobFlag(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantJobID     int64
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:      "forces job ID interpretation",
			args:      []string{"--job", "1234567", "-m", "test message"},
			wantJobID: 1234567,
			wantErr:   false,
		},
		{
			name:          "rejects non-numeric input",
			args:          []string{"--job", "abc123", "-m", "test"},
			wantErr:       true,
			wantErrSubstr: "--job requires numeric job ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var receivedJobID int64

			if !tt.wantErr {
				clitest.DaemonFromHandler(t, mockCommentHandler(t, &receivedJobID))
			} else {
				_ = mockCommentHandler(t, nil)
			}

			cmd := CommentCmd()
			cmd.SetArgs(tt.args)

			if tt.wantErr {
				cmd.SilenceUsage = true
				cmd.SilenceErrors = true
			}
			err := cmd.Execute()

			if tt.wantErr {
				require.Error(t, err, "expected error, got nil")
				require.ErrorContains(t, err, tt.wantErrSubstr, "expected error containing %q", tt.wantErrSubstr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantJobID, receivedJobID, "expected job_id %d, got %d", tt.wantJobID, receivedJobID)

			}
		})
	}
}

func TestCommentInvalidUTF8(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"positional", []string{"42", "fixed caf\xe9"}},
		{"flag", []string{"42", "-m", "fixed caf\xe9"}},
		{"editor", []string{"42"}},
		{"ref", []string{"bad\xffref", "ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "editor" {
				if runtime.GOOS == "windows" {
					t.Skip("requires a shell editor")
				}
				editor := filepath.Join(t.TempDir(), "editor")
				require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'fixed caf\\351' > \"$1\"\n"), 0o755))
				t.Setenv("EDITOR", editor)
			}
			var got map[string]any
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
				w.WriteHeader(http.StatusCreated)
			}))
			cmd := CommentCmd()
			cmd.SetArgs(append(tc.args, "--commenter", "Ren\xe9"))
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			err := cmd.Execute()
			if tc.name == "ref" {
				require.ErrorContains(t, err, "encode comment request")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "fixed caf�", got["comment"])
			assert.Equal(t, "Ren�", got["commenter"])
		})
	}
}

func TestCommentUnresolvedInvalidUTF8Ref(t *testing.T) {
	clitest.Chdir(t, testutil.InitTestRepo(t).Root)
	old := lifecycle.ServerAddr
	lifecycle.ServerAddr = "http://["
	t.Cleanup(func() { lifecycle.ServerAddr = old })
	cmd := CommentCmd()
	cmd.SetArgs([]string{"missing\xff", "ok"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	require.ErrorContains(t, cmd.Execute(), "invalid UTF-8")
}

func TestCommentResolvesTag(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ref       string
		annotated bool
	}{
		{"annotated", "v1", true},
		{"invalid UTF-8", "bad\xff", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewGitRepo(t)
			sha := repo.CommitFile("file.txt", "content", "first")
			if tc.annotated {
				repo.Run("tag", "-a", tc.ref, "-m", "release")
			} else {
				if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
					t.Skip("platform cannot create names with invalid UTF-8")
				}
				repo.Run("tag", tc.ref)
			}
			clitest.Chdir(t, repo.Dir)

			var body struct{ SHA string }
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/comment", r.URL.Path)
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				w.WriteHeader(http.StatusCreated)
				assert.NoError(t, json.NewEncoder(w).Encode(storage.Response{ID: 1}))
			}))
			cmd := CommentCmd()
			cmd.SetArgs([]string{tc.ref, "msg"})
			require.NoError(t, cmd.Execute())
			assert.Equal(t, sha, body.SHA)
		})
	}
}

func TestCommentCheckout(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	wantRoot := clitest.NormalizePath(t, repo.Root)
	sha := repo.CommitFile("file", "content", "initial")
	t.Cleanup(repo.Chdir())
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/comment" {
			return
		}
		var body map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, sha, body["sha"])
		assert.Equal(t, wantRoot, body["repo_path"])
		w.WriteHeader(http.StatusConflict)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"detail": "use roborev job comment --job <id>"}))
	}))
	cmd := CommentCmd()
	cmd.SetArgs([]string{"HEAD", "after"})
	require.EqualError(t, cmd.Execute(), "failed to add comment: use roborev job comment --job <id>")

	wt := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "--detach", wt, "HEAD")
	repo.CommitFile("file", "updated", "advance main")
	t.Chdir(wt)
	cmd = CommentCmd()
	cmd.SetArgs([]string{"HEAD", "after"})
	require.EqualError(t, cmd.Execute(), "failed to add comment: use roborev job comment --job <id>")
}
