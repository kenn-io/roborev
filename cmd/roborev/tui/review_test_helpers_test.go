package tui

import (
	"encoding/json"
	"net/http"

	"go.kenn.io/roborev/internal/storage"
)

// --- testModelOption functions for review tests ---

func withReview(r *storage.Review) testModelOption {
	return func(m *model) { m.currentReview = r }
}

func withDimensions(w, h int) testModelOption {
	return func(m *model) { m.width = w; m.height = h }
}

func withBranchName(b string) testModelOption {
	return func(m *model) { m.currentBranch = b }
}

func withClipboard(c ClipboardWriter) testModelOption {
	return func(m *model) { m.clipboard = c }
}

// --- Assertion helpers ---

// --- Mock review server handler ---

func mockReviewHandler(
	review storage.Review, responses []storage.Response,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			json.NewEncoder(w).Encode(review)
		case "/api/comments":
			json.NewEncoder(w).Encode(map[string]any{
				"responses": responses,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}
