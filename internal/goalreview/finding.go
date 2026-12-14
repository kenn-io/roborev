package goalreview

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/roborev/internal/kata"
)

// FindingThread is the selected, frozen discussion from a Kata issue.
type FindingThread struct {
	Ref       string           `json:"ref"`
	IssueUID  string           `json:"issue_uid"`
	Finding   int              `json:"finding"`
	Root      kata.FindingRoot `json:"root"`
	Truncated bool             `json:"truncated,omitempty"`
}

func ParseFindingRef(s string) (string, int, error) {
	project, rest, qualified := strings.Cut(s, "#")
	issue, number, ok := strings.Cut(rest, "/")
	n, err := strconv.Atoi(number)
	if !ok || !qualified || strings.TrimSpace(project) == "" || issue == "" || strings.ContainsAny(issue, "#/ \t\n\r") || err != nil || n < 1 || strconv.Itoa(n) != number {
		return "", 0, fmt.Errorf("finding selector must be project#issue/n")
	}
	return project + "#" + issue, n, nil
}

func NewFindingThread(ref, uid string, n int, a kata.ThreadAnalysis) (FindingThread, error) {
	if n < 1 || n > len(a.Roots) || a.Roots[n-1].State == "missing" {
		if a.Truncated {
			return FindingThread{}, fmt.Errorf("finding %d root not found in truncated comment list", n)
		}
		return FindingThread{}, fmt.Errorf("finding %d root not found", n)
	}
	root := a.Roots[n-1]
	if root.State != "complete" {
		return FindingThread{}, fmt.Errorf("finding %d has duplicate root comments", n)
	}
	root.Replies = slices.Clone(root.Replies)
	for i := range root.Replies {
		if root.Replies[i].ReasonState == kata.ReasonStateExplicit {
			root.Replies[i].Body = root.Replies[i].Evidence
			root.Replies[i].Evidence = ""
		}
	}
	root.Comment = nil
	root.Body = kata.StripFindingMarker(root.Body)
	slices.SortFunc(root.Replies, func(a, b kata.FindingReply) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.UID, b.UID)
	})
	return FindingThread{Ref: ref, IssueUID: uid, Finding: n, Root: root, Truncated: a.Truncated}, nil
}

func (s Snapshot) WithFindingThread(t FindingThread) Snapshot { s.Finding = &t; return s.canonical() }
