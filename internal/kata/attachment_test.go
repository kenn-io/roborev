package kata

import (
	"crypto/sha256"
	"encoding/hex"
	"go.kenn.io/roborev/internal/kata/katafake"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	ref.Size = maxReviewAttachmentBytes + 1
	_, err = readAttachmentContent(strings.NewReader(""), ref)
	require.ErrorContains(t, err, "ceiling")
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
	ref, err := c.ResolveAttachment(t.Context(), "abcd", id)
	require.NoError(t, err)
	assert.Equal(t, issue.Out.UID, ref.IssueUID)
	data, err := c.ReadAttachment(t.Context(), ref)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data))
	_, err = c.ResolveAttachment(t.Context(), "abcd", id[:10])
	require.Error(t, err)
	issue.Out.Metadata["attachment."+id] = map[string]any{"name": "spec.md", "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": maxReviewAttachmentBytes + 1, "sha256": hex.EncodeToString(sum[:])}
	_, err = c.ResolveAttachment(t.Context(), "abcd", id)
	require.Error(t, err)
}
