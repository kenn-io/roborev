package kata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/kata/katafake"
)

func TestAttachmentContentLimitsAndChecksum(t *testing.T) {
	sum := sha256.Sum256([]byte("abc"))
	ref := Attachment{Size: 3, SHA256: hex.EncodeToString(sum[:])}
	data, err := readAttachmentContent(strings.NewReader("abc"), ref)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data))
	_, err = readAttachmentContent(strings.NewReader("abcd"), ref)
	require.ErrorContains(t, err, "size mismatch")
	_, err = readAttachmentContent(strings.NewReader("ab"), ref)
	require.ErrorContains(t, err, "size mismatch")
	_, err = readAttachmentContent(strings.NewReader("xyz"), ref)
	require.ErrorContains(t, err, "checksum mismatch")
}

func TestResolveAttachmentAndRead(t *testing.T) {
	f := katafake.New(t)
	f.Token = testAPIKey
	issue := f.AddIssue(7, "abcd", "task", "")
	sum := sha256.Sum256([]byte("abc"))
	id := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	issue.Out.Metadata["attachment."+id] = map[string]any{"name": "spec.md", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": 3, "sha256": hex.EncodeToString(sum[:])}
	f.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/attachments/"+id+"/content") {
			_, _ = w.Write([]byte("abc"))
			return true
		}
		return false
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	refs, err := c.ResolveAttachments(t.Context(), "abcd", []string{id})
	require.NoError(t, err)
	require.Len(t, refs, 1)
	ref := refs[0]
	assert.Equal(t, issue.Out.UID, ref.IssueUID)
	data, err := c.ReadAttachment(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data))
	bad := ref
	bad.Size = maxReviewAttachmentBytes + 1
	requests := len(f.AllRequests())
	_, err = c.ReadAttachment(t.Context(), bad)
	require.Error(t, err)
	assert.Len(t, f.AllRequests(), requests)
	_, err = c.ResolveAttachments(t.Context(), "abcd", []string{id[:10]})
	require.ErrorIs(t, err, ErrRequestRejected)
	issue.Out.Metadata["attachment."+id] = map[string]any{"name": "spec.md", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": maxReviewAttachmentBytes + 1, "sha256": hex.EncodeToString(sum[:])}
	_, err = c.ResolveAttachments(t.Context(), "abcd", []string{id})
	require.Error(t, err)
}

func TestResolveAttachmentsReadsIssueOnce(t *testing.T) {
	f := katafake.New(t)
	issue := f.AddIssue(7, "abcd", "task", "")
	ids := []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "01ARZ3NDEKTSV4RRFFQ69G5FAW"}
	sum := sha256.Sum256([]byte("abc"))
	for _, id := range ids {
		issue.Out.Metadata["attachment."+id] = map[string]any{"name": id + ".md", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": 3, "sha256": hex.EncodeToString(sum[:])}
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	refs, err := c.ResolveAttachments(t.Context(), "abcd", ids)
	require.NoError(t, err)
	require.Len(t, refs, 2)
	count := 0
	for _, r := range f.Requests() {
		if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/issues/abcd") {
			count++
		}
	}
	assert.Equal(t, 1, count)
}

func TestAttachmentDownloadPreservesKataError(t *testing.T) {
	f := katafake.New(t)
	issue := f.AddIssue(7, "abcd", "task", "")
	id := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	sum := sha256.Sum256([]byte("abc"))
	issue.Out.Metadata["attachment."+id] = map[string]any{"name": "spec.md", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": 3, "sha256": hex.EncodeToString(sum[:])}
	f.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/content") {
			f.Fail(w, http.StatusGone, "version_pruned", "version is gone")
			return true
		}
		return false
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	refs, err := c.ResolveAttachments(t.Context(), "abcd", []string{id})
	require.NoError(t, err)
	require.Len(t, refs, 1)
	_, err = c.ReadAttachment(t.Context(), refs[0])
	require.ErrorIs(t, err, ErrNotFound)
	assert.Equal(t, "version_pruned", ErrorCode(err))
	require.ErrorContains(t, err, "version is gone")
}

func TestAttachmentMetadataMarkdownAndMissingChecksum(t *testing.T) {
	id := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	meta := map[string]any{"name": "SPEC.MD", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": 3, "sha256": strings.Repeat("a", 64)}
	metadata := map[string]any{"attachment." + id: meta}
	ref, err := decodeAttachment(metadata, "issue", "abcd", "project", id)
	require.NoError(t, err)
	assert.Equal(t, "SPEC.MD", ref.Name)
	delete(meta, "sha256")
	_, err = decodeAttachment(metadata, "issue", "abcd", "project", id)
	require.ErrorIs(t, err, ErrInvalidResponse)
	require.ErrorContains(t, err, "upgrade Kata")
	require.ErrorContains(t, err, "reattach")
}

type delayedAttachmentBody struct {
	doneCh <-chan struct{}
	err    func() error
	delay  time.Duration
	done   bool
}

func (b *delayedAttachmentBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	select {
	case <-time.After(b.delay):
		b.done = true
		return copy(p, "abc"), nil
	case <-b.doneCh:
		return 0, b.err()
	}
}

func (*delayedAttachmentBody) Close() error { return nil }

func TestAttachmentTransferDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		timeout       time.Duration
		callerTimeout time.Duration
		delay         time.Duration
		attachment    bool
		wantSuccess   bool
	}{
		{"default attachment", 0, 0, 6 * time.Second, true, true},
		{"transfer deadline", 0, 0, 76 * time.Minute, true, false},
		{"explicit attachment", 2 * time.Second, 0, 6 * time.Second, true, false},
		{"caller deadline", 0, 2 * time.Second, 6 * time.Second, true, false},
		{"default JSON", 0, 0, 6 * time.Second, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: &delayedAttachmentBody{doneCh: r.Context().Done(), err: r.Context().Err, delay: tc.delay}}, nil
				})}
				tr := transportFor(t, "https://kata.example.com", "key", func(o *transportOptions) { o.HTTPClient = client; o.Timeout = tc.timeout })
				ctx := t.Context()
				if tc.callerTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.callerTimeout)
					defer cancel()
				}
				resp, err := tr.send(ctx, http.MethodGet, "/content", nil, nil, nil, tc.attachment, http.StatusOK)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				data, err := io.ReadAll(resp.Body)
				if tc.wantSuccess {
					require.NoError(t, err)
					assert.Equal(t, "abc", string(data))
				} else {
					require.Error(t, err)
				}
			})
		})
	}
}
