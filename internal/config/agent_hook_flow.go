package config

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"gonum.org/v1/gonum/graph/formats/dot"
	"gonum.org/v1/gonum/graph/formats/dot/ast"
)

// AgentHookReviewFlow pairs an optional valid flow with its trusted source.
// An empty Ref identifies the working tree fallback.
type AgentHookReviewFlow struct{ Text, Ref string }

func AgentHookFlowValue(value any) (string, error) {
	if value == nil {
		return "", nil
	}
	flow, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("agent_hook.review_flow must be a string")
	}
	flow = strings.TrimSpace(strings.ReplaceAll(flow, "\r\n", "\n"))
	if flow == "" {
		return "", nil
	}
	// Gonum lacks DOT string concatenation and checks edge operators only in
	// undirected graphs; the spliced text feeds the parser only.
	parsed, err := dot.ParseString(joinDOTStringConcat(flow))
	if err != nil {
		return "", fmt.Errorf("agent_hook.review_flow: %w", err)
	}
	if len(parsed.Graphs) != 1 {
		return "", fmt.Errorf("agent_hook.review_flow must be one DOT graph")
	}
	if err := checkDOTEdgeOps(parsed.Graphs[0].Directed, parsed.Graphs[0].Stmts); err != nil {
		return "", fmt.Errorf("agent_hook.review_flow: %w", err)
	}
	return flow, nil
}

// joinDOTStringConcat splices `"a" + "b"` into `"ab"`, following the
// lexical rules of Gonum's DOT grammar for strings, HTML strings and
// comments. Any other `+` is left for the parser to reject.
func joinDOTStringConcat(src string) string {
	var out strings.Builder
	// skipSpace returns the index after whitespace and comments at i.
	skipSpace := func(i int) int {
		for i < len(src) {
			switch {
			case strings.ContainsRune(" \t\r\n", rune(src[i])):
				i++
			case src[i] == '#' || strings.HasPrefix(src[i:], "//"):
				end := strings.IndexByte(src[i:], '\n')
				if end < 0 {
					return len(src)
				}
				i += end + 1
			case strings.HasPrefix(src[i:], "/*"):
				end := strings.Index(src[i+2:], "*/")
				if end < 0 {
					return len(src)
				}
				i += end + 4
			default:
				return i
			}
		}
		return i
	}
	for i := 0; i < len(src); {
		if next := skipSpace(i); next != i {
			out.WriteString(src[i:next])
			i = next
			continue
		}
		switch src[i] {
		case '"':
			out.WriteByte('"')
			i++
			for i < len(src) {
				switch src[i] {
				case '\\':
					end := min(i+2, len(src))
					out.WriteString(src[i:end])
					i = end
					continue
				case '"':
					if plus := skipSpace(i + 1); plus < len(src) && src[plus] == '+' {
						if open := skipSpace(plus + 1); open < len(src) && src[open] == '"' {
							i = open + 1
							continue
						}
					}
				default:
					out.WriteByte(src[i])
					i++
					continue
				}
				break
			}
			if i < len(src) {
				out.WriteByte('"')
				i++
			}
		case '<':
			depth := 0
			start := i
			for i < len(src) {
				if src[i] == '<' {
					depth++
				} else if src[i] == '>' {
					depth--
				}
				i++
				if depth == 0 {
					break
				}
			}
			out.WriteString(src[start:i])
		default:
			out.WriteByte(src[i])
			i++
		}
	}
	return out.String()
}

// checkDOTEdgeOps requires -> in a digraph and -- in a graph.
func checkDOTEdgeOps(directed bool, stmts []ast.Stmt) error {
	checkVertex := func(v ast.Vertex) error {
		if sub, ok := v.(*ast.Subgraph); ok {
			return checkDOTEdgeOps(directed, sub.Stmts)
		}
		return nil
	}
	for _, stmt := range stmts {
		switch stmt := stmt.(type) {
		case *ast.Subgraph:
			if err := checkDOTEdgeOps(directed, stmt.Stmts); err != nil {
				return err
			}
		case *ast.EdgeStmt:
			if err := checkVertex(stmt.From); err != nil {
				return err
			}
			for edge := stmt.To; edge != nil; edge = edge.To {
				if edge.Directed != directed {
					if directed {
						return fmt.Errorf("digraph edges must use ->: %s", stmt)
					}
					return fmt.Errorf("graph edges must use --: %s", stmt)
				}
				if err := checkVertex(edge.Vertex); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// resolveDefaultBranchRef returns the default branch name and its fully
// qualified ref, so a local branch named origin/main cannot shadow the
// remote default branch.
func resolveDefaultBranchRef(ctx context.Context, repoPath string) (ref, fullRef string, err error) {
	ref, err = gitrepo.DefaultBranch(ctx, repoPath)
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil || ref == "" {
		return "", "", nil
	}
	if !strings.HasPrefix(ref, "origin/") {
		return ref, "refs/heads/" + ref, nil
	}
	remoteHead, err := gitcmd.New().Output(ctx, repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil {
		return ref, "", err
	}
	switch remoteHeadRef := strings.TrimSpace(string(remoteHead)); remoteHeadRef {
	case "refs/remotes/" + ref:
		return ref, remoteHeadRef, nil
	case "refs/remotes/origin/" + ref:
		// DefaultBranch found a local branch with an origin/ prefix.
		return ref, "refs/heads/" + ref, nil
	default:
		return ref, "", fmt.Errorf("origin/HEAD changed while resolving default branch %q", ref)
	}
}

// LoadAgentHookReviewFlow never falls back after an error in trusted config.
func LoadAgentHookReviewFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	if strings.TrimSpace(repoPath) == "" {
		return AgentHookReviewFlow{}, nil
	}
	ref, fullRef, err := resolveDefaultBranchRef(ctx, repoPath)
	if err != nil {
		return AgentHookReviewFlow{Ref: ref}, err
	}
	var cfg *RepoConfig
	if ref != "" {
		cfg, _, err = loadRepoConfigFromRefWithRawContext(ctx, repoPath, fullRef)
		if err != nil {
			return AgentHookReviewFlow{Ref: ref}, err
		}
	}
	result := AgentHookReviewFlow{Ref: ref}
	if cfg == nil {
		result.Ref = ""
		cfg, _, err = loadRepoConfigWithRawPath(filepath.Join(repoPath, ".roborev.toml"))
		if err != nil {
			return result, err
		}
	}
	if ctx.Err() != nil {
		return AgentHookReviewFlow{}, ctx.Err()
	}
	if cfg != nil {
		result.Text, err = AgentHookFlowValue(cfg.AgentHook.ReviewFlow)
	}
	return result, err
}
