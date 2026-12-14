package kata

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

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
	require.Error(t, err)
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
