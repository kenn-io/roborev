package kata

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// archiveSem serializes in-process list-then-add pairs across clients so
// concurrent local reviews referencing the same issue do not race to attach
// duplicates.
var archiveSem = make(chan struct{}, 1)

var _ RubricArchiver = (*CLIClient)(nil)

func (c *CLIClient) resolveProjectID(ctx context.Context, project string) (int64, error) {
	c.projectIDsMu.Lock()
	id, ok := c.projectIDs[project]
	c.projectIDsMu.Unlock()
	if ok {
		return id, nil
	}
	out, err := c.run(ctx, c, []string{"projects", "show", "--json", "--", project}, nil)
	if err != nil {
		return 0, fmt.Errorf("resolve project: %w", err)
	}
	var p struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	if err := json.Unmarshal(out, &p); err != nil || p.Project.ID <= 0 {
		return 0, fmt.Errorf("resolve project: missing project identity")
	}
	c.projectIDsMu.Lock()
	if c.projectIDs == nil {
		c.projectIDs = make(map[string]int64)
	}
	c.projectIDs[project] = p.Project.ID
	c.projectIDsMu.Unlock()
	return p.Project.ID, nil
}

// ResolveArchiveIssue compares identities returned by Kata, rather than
// inferring a project from the spelling of a possibly moved reference.
func (c *CLIClient) ResolveArchiveIssue(ctx context.Context, project, ref string) (ArchiveIssue, error) {
	projectID, err := c.resolveProjectID(ctx, project)
	if err != nil {
		return ArchiveIssue{}, err
	}
	out, err := c.run(ctx, c, []string{"show", "--json", "--project", project, "--", ref}, nil)
	if err != nil {
		return ArchiveIssue{}, fmt.Errorf("resolve issue: %w", err)
	}
	var result struct {
		Issue struct {
			ProjectID int64  `json:"project_id"`
			UID       string `json:"uid"`
			ShortID   string `json:"short_id"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.Issue.ProjectID <= 0 || result.Issue.UID == "" || result.Issue.ShortID == "" {
		return ArchiveIssue{}, fmt.Errorf("resolve issue: Kata did not return complete identity; update Kata and retry")
	}
	if result.Issue.ProjectID != projectID {
		return ArchiveIssue{}, fmt.Errorf("issue %s moved outside project %s; update the commit reference", ref, project)
	}
	return ArchiveIssue{UID: result.Issue.UID, ShortID: result.Issue.ShortID}, nil
}

// supportsAttachmentReuse caches only successful help probes. A failed probe
// is retried by the next archive attempt.
func (c *CLIClient) supportsAttachmentReuse(ctx context.Context) (bool, error) {
	if state := c.archiveReuse.Load(); state != 0 {
		return state == 2, nil
	}
	out, err := c.run(ctx, c, []string{"docbank", "attachments", "add", "--help"}, nil)
	if err != nil {
		return false, fmt.Errorf("probe attachment reuse: %w", err)
	}
	state := uint32(1)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && isReuseExistingFlag(fields[0]) {
			state = 2
			break
		}
	}
	c.archiveReuse.Store(state)
	return state == 2, nil
}

// isReuseExistingFlag matches the flag column of Kata's help, including the
// value syntax used by newer releases.
func isReuseExistingFlag(field string) bool {
	rest, ok := strings.CutPrefix(field, "--reuse-existing")
	return ok && (rest == "" || strings.HasPrefix(rest, "[=") || strings.HasPrefix(rest, "="))
}

// ArchiveRubric uses atomic reuse when available, or serializes the legacy
// list/add pair within this process.
func (c *CLIClient) ArchiveRubric(ctx context.Context, project string, issue ArchiveIssue, name string, data []byte) error {
	reuse, err := c.supportsAttachmentReuse(ctx)
	if err != nil {
		return err
	}
	if !reuse {
		sem := archiveSem
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return ctx.Err()
		}
		out, err := c.run(ctx, c, []string{"docbank", "attachments", "ls", "--json", "--project", project, "--", issue.ShortID}, nil)
		if err != nil {
			return fmt.Errorf("list attachments: %w", err)
		}
		var listed struct {
			Attachments map[string]struct {
				Name string `json:"name"`
			} `json:"attachments"`
		}
		if err := json.Unmarshal(out, &listed); err != nil {
			return fmt.Errorf("parse attachments: %w", err)
		}
		if listed.Attachments == nil {
			return fmt.Errorf("parse attachments: missing attachments")
		}
		for _, item := range listed.Attachments {
			if item.Name == name {
				return nil
			}
		}
	}
	dir, err := os.MkdirTemp("", "roborev-rubric-*")
	if err != nil {
		return fmt.Errorf("create rubric temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return fmt.Errorf("write rubric: %w", err)
	}
	args := []string{"docbank", "attachments", "add", "--json", "--project", project}
	if reuse {
		args = append(args, "--reuse-existing")
	}
	args = append(args, "--", issue.ShortID, file)
	out, err := c.run(ctx, c, args, nil)
	if err != nil {
		return fmt.Errorf("add attachment: %w", err)
	}
	var added struct {
		Results []struct {
			ID string `json:"attachment_id"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &added); err != nil {
		return fmt.Errorf("parse add attachment: %w", err)
	}
	if len(added.Results) != 1 || added.Results[0].ID == "" {
		return fmt.Errorf("add attachment failed: %s", string(out))
	}
	return nil
}
