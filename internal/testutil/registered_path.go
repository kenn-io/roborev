package testutil

import (
	"fmt"
	"net/http"
)

// RegisteredPath serves a repository detail lookup for a single stored path.
func RegisteredPath(path, stored string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("identifier") != path {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status":404,"detail":"repository not found"}`)
			return
		}
		fmt.Fprintf(w, `{"repo":{"id":1,"name":"project","root_path":%q}}`, stored)
	}
}
