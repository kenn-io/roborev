package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

func runGoalAttachments(cmd *cobra.Command, root string, options goalreview.AgentOptions, issue, spec, plan, confirm string, wait, quiet, all bool) error {
	if err := ensureDaemon(); err != nil {
		return err
	}
	ep := getDaemonEndpoint()
	req := daemon.GoalAttachmentsRequest{RepoPath: root, Issue: issue, Spec: spec, Plan: plan, ConfirmDigest: confirm, Agent: options.Agent, Model: options.Model, Provider: options.Provider, Reasoning: options.Reasoning}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	resp, err := ep.APIClient(0).GoalReviewAttachmentsRaw(cmd.Context(), nil, roborevclient.WithBody(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("daemon does not support attachment reviews; restart it on this version")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("attachment goal review failed: %s", sanitizeSearchSingleLine(string(body)))
	}
	var result daemon.GoalAttachmentsResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if result.Job != nil {
		if !quiet {
			cmd.Println(describeEnqueue(*result.Job, 0, false))
		}
		if wait {
			return silenceIfExit(cmd, waitForJob(cmd, ep, result.Job.ID, quiet, all))
		}
		return nil
	}
	printGoalAttachments(cmd, result)
	return silenceIfExit(cmd, &exitError{code: 1})
}

func printGoalAttachments(cmd *cobra.Command, result daemon.GoalAttachmentsResponse) {
	p := result.Preview
	safe := sanitizeSearchSingleLine
	uid := ""
	if len(p.Artifacts) > 0 {
		uid = p.Artifacts[0].Attachment.IssueUID
	}
	cmd.Printf("Kata issue: %s#%s (%s), %d open issues included\n", safe(p.Project), safe(p.Issue), safe(uid), p.OpenIssues)
	for _, item := range p.Artifacts {
		a := item.Attachment
		cmd.Printf("%s  %s  %d bytes\n      attachment %s  version %s  origin %s\n      sha256 %s\n", safe(item.Kind), safe(a.Name), a.Size, safe(a.ID), safe(a.Version), safe(a.Origin), safe(a.SHA256))
	}

	cmd.Printf("Sent to: %s (%s); provider: %s; reasoning: %s; backup: %s (%s)\n", safe(p.Agent), safe(p.Model), safe(p.Provider), safe(p.Reasoning), safe(p.BackupAgent), safe(p.BackupModel))
	if p.BudgetRouting {
		cmd.Println("Budget routing may choose another goal reviewer.")
	}
	cmd.Printf("Stored in: this daemon's review database; PostgreSQL sync: %t\nLarge prompts may also be written under %s.\nThe stored prompt keeps these documents and the open issues after the attachment is removed.\n\nNot submitted. To submit this preview, add --confirm-attachments %s\n", p.Sync, safe(p.SnapshotDir), safe(result.Digest))
}

func attachmentOptionsChanged(cmd *cobra.Command) bool {
	for _, name := range []string{"attachment-issue", "spec-attachment", "plan-attachment", "confirm-attachments"} {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

func validateAttachmentOptions(cmd *cobra.Command, issue, spec, plan string) error {
	allowed := map[string]bool{"repo": true, "type": true, "agent": true, "model": true, "provider": true, "reasoning": true, "fast": true, "quiet": true, "wait": true, "all": true, "attachment-issue": true, "spec-attachment": true, "plan-attachment": true, "confirm-attachments": true}
	var unsupported string
	cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Changed && !allowed[flag.Name] && unsupported == "" {
			unsupported = flag.Name
		}
	})
	if unsupported != "" {
		return fmt.Errorf("attachment reviews do not support --%s", unsupported)
	}
	if strings.TrimSpace(issue) == "" || strings.TrimSpace(spec) == "" {
		return fmt.Errorf("--attachment-issue and --spec-attachment are required together")
	}
	if cmd.Flags().Changed("plan-attachment") && strings.TrimSpace(plan) == "" {
		return fmt.Errorf("--plan-attachment must not be empty")
	}
	return nil
}
