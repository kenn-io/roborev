// Package provenance resolves untrusted session evidence for review prompts.
package provenance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

type (
	Input struct{ SHA, Message string }
	turn  struct {
		Heuristic bool   `json:"heuristic"`
		Text      string `json:"text"`
		Ordinal   int    `json:"ordinal"`
	}
)

type link struct {
	SHA       string `json:"sha"`
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
	Missing   bool   `json:"missing"`
	Ambiguous bool   `json:"ambiguous"`
	Turn      *turn  `json:"turn"`
}

// AgentsView v0.48.0 internal/db/git/trailers.go defines the trailer grammar.
var (
	trailerLine  = regexp.MustCompile(`(?i)^Agent-Session[ \t]*[:=][ \t]*(.*)$`)
	trailerValue = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}:[A-Za-z0-9][A-Za-z0-9:._-]{0,127}$`)
)

// Lookup returns all local trailer evidence and any matching provider evidence.
// A provider error leaves trailer evidence intact.
func Lookup(ctx context.Context, client *http.Client, endpoint, token string, inputs []Input) (output string, lookupErr error) {
	var b strings.Builder
	matched := make(map[int]map[string]bool)
	indices := make(map[string]int, len(inputs))
	for i, in := range inputs {
		indices[strings.ToLower(in.SHA)] = i
	}
	defer func() {
		var fallback strings.Builder
		for i, in := range inputs {
			for _, line := range strings.Split(in.Message, "\n") {
				if m := trailerLine.FindStringSubmatch(line); m != nil {
					value := strings.TrimSpace(m[1])
					id := archiveID(value)
					if trailerValue.MatchString(value) && !matched[i][id] {
						if matched[i] == nil {
							matched[i] = make(map[string]bool)
						}
						matched[i][id] = true
						fmt.Fprintf(&fallback, "Commit %s: session %s (commit trailer only)\n", in.SHA, value)
					}
				}
			}
		}
		output = fallback.String() + b.String()
	}()
	if endpoint == "" || len(inputs) == 0 {
		return b.String(), nil
	}
	if client == nil {
		client = http.DefaultClient
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// AgentsView v0.48.0 internal/server/huma_routes_commits.go permits 1–200 SHAs.
	const maxBatch = 200
	for start := 0; start < len(inputs); start += maxBatch {
		end := min(start+maxBatch, len(inputs))
		batch := inputs[start:end]
		shas := make([]string, 0, len(batch))
		for _, in := range batch {
			shas = append(shas, in.SHA)
		}
		data, _ := json.Marshal(struct {
			SHAs []string `json:"shas"`
		}{shas})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/api/v1/commits/sessions", bytes.NewReader(data))
		if err != nil {
			return b.String(), fmt.Errorf("invalid AgentsView URL")
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := copyClient.Do(req)
		if err != nil {
			return b.String(), fmt.Errorf("AgentsView lookup request failed")
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
			resp.Body.Close()
			return b.String(), nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return b.String(), fmt.Errorf("AgentsView lookup HTTP %d", resp.StatusCode)
		}
		var payload struct {
			Commits []struct {
				SHA   string `json:"sha"`
				Links []link `json:"links"`
			} `json:"commits"`
		}
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil {
			return b.String(), fmt.Errorf("invalid AgentsView response")
		}
		for _, match := range payload.Commits {
			i, ok := indices[strings.ToLower(match.SHA)]
			if !ok {
				continue
			}
			in := inputs[i]
			for _, l := range match.Links {
				if len(l.SHA) < len(in.SHA) {
					for j, other := range inputs {
						if j != i && !strings.EqualFold(in.SHA, other.SHA) && strings.HasPrefix(strings.ToLower(other.SHA), strings.ToLower(l.SHA)) {
							l.Ambiguous = true
							break
						}
					}
				}
				if matched[i] == nil {
					matched[i] = make(map[string]bool)
				}
				matched[i][l.SessionID] = true
				fmt.Fprintf(&b, "Commit %s: session %s (%s", in.SHA, l.SessionID, l.Source)
				if l.Missing {
					b.WriteString("; session deleted or unavailable")
				}
				if l.Ambiguous {
					b.WriteString("; ambiguous commit match")
				}
				b.WriteString(")\n")
				if !l.Missing && !l.Ambiguous && l.Turn != nil && l.Turn.Text != "" {
					if l.Turn.Heuristic {
						b.WriteString("Writing prompt excerpt (estimated; may be incomplete):\n")
					} else {
						b.WriteString("Writing prompt excerpt (may be incomplete):\n")
					}
					b.WriteString(l.Turn.Text)
					b.WriteByte('\n')
				}
			}
		}
	}
	return b.String(), nil
}

// AgentsView v0.48.0 trailerIdentityOwners stores Claude IDs without the prefix.
func archiveID(value string) string {
	return strings.TrimPrefix(value, "claude:")
}
