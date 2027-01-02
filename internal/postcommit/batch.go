package postcommit

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/atomicfile"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
)

const (
	StateVersion      = 1
	lockRetryInterval = 10 * time.Millisecond
)

// LockTimeout bounds how long a hook waits for a concurrent
// hook's batch lock. A stuck or suspended holder must never block the user's
// later commits: the waiter logs and bails, and because its checkpoint is
// unchanged, the next hook run retries the same range. Tests shorten it.
var LockTimeout = 10 * time.Second

type BatchState struct {
	Version  int                   `json:"version"`
	Branches map[string]BatchEntry `json:"branches"`
}

// BatchEntry records a branch's pending review range: Checkpoint is
// the last reviewed boundary and Tip the branch head last observed by a state
// write. The tip identifies which history the range belongs to, so a branch
// name reused after a rename can neither hide nor steal another history's
// pending commits.
type BatchEntry struct {
	Checkpoint string `json:"checkpoint"`
	Tip        string `json:"tip,omitempty"`
}

// UnmarshalJSON accepts the earlier bare-checkpoint string form so state
// files written before tips were recorded keep their pending ranges.
func (e *BatchEntry) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &e.Checkpoint)
	}
	type entryAlias BatchEntry
	var alias entryAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*e = BatchEntry(alias)
	return nil
}

type Decision struct {
	Enabled            bool
	Track              bool
	Ready              bool
	Branch             string
	Head               string
	Checkpoint         string
	Pending            int
	Reason             string
	ClearCheckpoint    bool
	HadPending         bool
	PreserveCheckpoint bool
	statePath          string
	state              BatchState
}

func (d Decision) AccumulatedRef() string {
	if d.Head == "" {
		return "HEAD"
	}
	if d.Checkpoint == "" {
		return d.Head
	}
	return d.Checkpoint + ".." + d.Head
}

func NewState() BatchState {
	return BatchState{
		Version:  StateVersion,
		Branches: make(map[string]BatchEntry),
	}
}

func StatePath(repoPath string) (string, error) {
	gitDir, err := git.ResolveGitCommonDir(repoPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(gitDir, "roborev", "post-commit-batches.json"), nil
}

func AcquireLock(
	ctx context.Context, repoPath string,
) (func() error, error) {
	statePath, err := StatePath(repoPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	lock := flock.New(filepath.Join(filepath.Dir(statePath), "post-commit.lock"))
	// TryLockContext retries at this interval until it acquires the lock or
	// the bounded context expires; the context governs only acquisition, not
	// how long the lock is held.
	lockCtx, cancel := context.WithTimeout(ctx, LockTimeout)
	defer cancel()
	locked, err := lock.TryLockContext(lockCtx, lockRetryInterval)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("lock not acquired")
	}
	return lock.Unlock, nil
}

func LoadState(
	path string,
) (BatchState, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), false, nil
	}
	if err != nil {
		return BatchState{}, false, err
	}
	defer f.Close()

	var state BatchState
	decoder := jsontext.NewDecoder(f)
	if err := json.UnmarshalDecode(decoder, &state, json.RejectUnknownMembers(true)); err != nil {
		return BatchState{}, true, fmt.Errorf("decode state: %w", err)
	}
	var extra any
	if err := json.UnmarshalDecode(decoder, &extra, json.RejectUnknownMembers(true)); !errors.Is(err, io.EOF) {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return BatchState{}, true, fmt.Errorf("decode state: %w", err)
	}
	if state.Version != StateVersion {
		return BatchState{}, true, fmt.Errorf(
			"unsupported state version %d", state.Version,
		)
	}
	if state.Branches == nil {
		state.Branches = make(map[string]BatchEntry)
	}
	return state, true, nil
}

func SaveState(path string, state BatchState) error {
	if state.Branches == nil {
		state.Branches = make(map[string]BatchEntry)
	}
	state.Version = StateVersion
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	f, err := os.CreateTemp(filepath.Dir(path), ".post-commit-batches-*.json")
	if err != nil {
		return fmt.Errorf("create temporary state: %w", err)
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)

	encoder := jsontext.NewEncoder(f, jsontext.WithIndent("  "))
	if err := json.MarshalEncode(encoder, state); err != nil {
		f.Close()
		return fmt.Errorf("encode state: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close state: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("secure state: %w", err)
	}
	if err := atomicfile.Replace(tmpPath, path); err != nil {
		return fmt.Errorf("replace state: %w", err)
	}
	return nil
}

func PlanBatch(
	ctx context.Context,
	root string,
	batchSize int,
	quietPeriod bool,
) Decision {
	decision := Decision{Ready: true}
	statePath, pathErr := StatePath(root)
	if batchSize < 2 && !quietPeriod {
		return planDisabledBatch(ctx, root, statePath, pathErr, decision)
	}

	decision.Enabled = true
	decision.Track = true
	decision.statePath = statePath
	branch := git.GetCurrentBranch(root)
	headRef := "HEAD"
	if branch != "" {
		headRef = "refs/heads/" + branch
	}
	head, headErr := git.ResolveSHACtx(ctx, root, headRef)
	if pathErr != nil {
		return failOpen(branch, head, "resolve state path: "+pathErr.Error())
	}
	if headErr != nil {
		return failOpenAt(
			branch, "", statePath, "resolve HEAD: "+headErr.Error(),
		)
	}
	if branch == "" {
		return failOpenAt(
			"", head, statePath, "detached HEAD cannot keep branch batch state",
		)
	}

	state, _, err := LoadState(statePath)
	if err != nil {
		return failOpenAt(
			branch, head, statePath, "load batch state: "+err.Error(),
		)
	}
	checkpoint, hasCheckpoint, stateChanged, _ := planCommitCheckpoint(
		ctx, root, branch, head, &state,
	)
	if !hasCheckpoint || checkpoint == "" {
		checkpoint, err = git.ResolveSHACtx(ctx, root, head+"^1")
		if err != nil {
			return failOpenWithState(
				branch, head, statePath,
				"resolve initial checkpoint: "+err.Error(),
				state,
			)
		}
	}
	// The tip names the observed end of the pending range, so it must track
	// every new commit: a stale tip understates the range and would let
	// another branch adopt and delete pending commits it doesn't cover.
	entry := BatchEntry{Checkpoint: checkpoint, Tip: head}
	if state.Branches[branch] != entry {
		state.Branches[branch] = entry
		stateChanged = true
	}
	if stateChanged {
		if err := SaveState(statePath, state); err != nil {
			return failOpenWithState(
				branch, head, statePath, "update batch state: "+err.Error(), state,
			)
		}
	}

	pending, onChain, err := git.FirstParentDistance(
		ctx, root, checkpoint, head,
	)
	if err != nil {
		if _, resolveErr := git.ResolveSHACtx(
			ctx, root, checkpoint+"^{commit}",
		); resolveErr == nil {
			return recoverOffChain(
				ctx, root, branch, head, checkpoint, statePath,
				"count first-parent commits: "+err.Error(), state,
			)
		}
		return failOpenWithState(
			branch, head, statePath, "count first-parent commits: "+err.Error(),
			state,
		)
	}
	if !onChain {
		return recoverOffChain(
			ctx, root, branch, head, checkpoint, statePath,
			"checkpoint is not on HEAD first-parent chain", state,
		)
	}

	decision.Ready = batchSize >= 2 && pending >= batchSize
	decision.Branch = branch
	decision.Head = head
	decision.Checkpoint = checkpoint
	decision.Pending = pending
	decision.state = state
	return decision
}

func orphanedBatchEntries(ctx context.Context, root, branch string, state BatchState) map[string]BatchEntry {
	if _, own := state.Branches[branch]; len(state.Branches) == 0 || (len(state.Branches) == 1 && own) {
		return nil
	}
	live, err := git.LocalBranchSet(ctx, root)
	if err != nil {
		return nil
	}
	orphans := make(map[string]BatchEntry)
	for name, entry := range state.Branches {
		if _, exists := live[name]; !exists && name != branch && entry.Checkpoint != "" {
			orphans[name] = entry
		}
	}
	return orphans
}

// Prune only at commit time. During a push, a later tag may still need
// a pending range that no local branch holds.
func planCommitCheckpoint(ctx context.Context, root, branch, head string, state *BatchState) (string, bool, bool, bool) {
	orphans := orphanedBatchEntries(ctx, root, branch, *state)
	pruned := pruneOrphanedBatches(ctx, root, state, orphans)
	checkpoint, found, changed, hadPending := resolveCheckpoint(ctx, root, branch, head, state, orphans)
	return checkpoint, found, changed || pruned, hadPending
}

func pruneOrphanedBatches(ctx context.Context, root string, state *BatchState, orphans map[string]BatchEntry) bool {
	oldest := make(map[string]string, len(orphans))
	var commits []string
	for name, entry := range orphans {
		if entry.Tip != "" {
			oldest[name] = git.OldestFirstParentCommit(ctx, root, entry.Checkpoint, entry.Tip)
			commits = append(commits, oldest[name])
		}
	}
	pruned := false
	if unheld, err := git.UnheldCommits(ctx, root, commits); err == nil {
		for name, commit := range oldest {
			if unheld[commit] {
				delete(state.Branches, name)
				delete(orphans, name)
				pruned = true
			}
		}
	}
	return pruned
}

// resolveCheckpoint returns the branch's checkpoint, adopting
// orphaned state entries when that widens the pending range. An orphaned
// entry — a stored branch name that no longer resolves, typically left by a
// branch rename or deletion — whose recorded range lies on this branch's
// first-parent chain marks commits that were counted as pending but never
// reviewed. Adoption is deliberately evidence-free: a wrong adoption costs at
// most a redundant review, while discarding a checkpoint can silently skip
// commits. Drop adopted or covered entries.
func resolveCheckpoint(
	ctx context.Context,
	root, branch, head string,
	state *BatchState,
	orphans map[string]BatchEntry,
) (checkpoint string, hasCheckpoint, stateChanged, hadPending bool) {
	// Rewinding a reviewed tip after an amend can make a finished batch look pending.
	before := state.Branches[branch]
	hadPending = before.Checkpoint != before.Tip
	changed := propagateEscapedRange(ctx, root, branch, head, state)
	own, hasOwn := state.Branches[branch]
	if len(orphans) == 0 {
		return own.Checkpoint, hasOwn, changed, hadPending
	}
	baseline, ok := checkpointBaseline(ctx, root, own.Checkpoint, head)
	if !ok {
		return own.Checkpoint, hasOwn, changed, hadPending
	}
	adopted := ""
	adoptedPending := baseline
	for name, entry := range orphans {
		pending, onChain, err := git.FirstParentDistance(
			ctx, root, entry.Checkpoint, head,
		)
		if err != nil || !onChain {
			continue
		}
		// The recorded tip decides which history the range belongs to: a tip
		// off this chain means the checkpoint is merely a shared ancestor and
		// the pending commits live on some other branch.
		if entry.Tip != "" && entry.Tip != head {
			_, tipOnChain, err := git.FirstParentDistance(
				ctx, root, entry.Tip, head,
			)
			if err != nil || !tipOnChain {
				continue
			}
		}
		hadPending = hadPending || entry.Checkpoint != entry.Tip
		delete(state.Branches, name)
		changed = true
		if pending >= adoptedPending {
			adopted = entry.Checkpoint
			adoptedPending = pending
		}
	}
	if adopted == "" {
		return own.Checkpoint, hasOwn, changed, hadPending
	}
	state.Branches[branch] = BatchEntry{Checkpoint: adopted, Tip: head}
	return adopted, true, true, hadPending
}

// propagateEscapedRange handles an entry whose recorded tip is no
// longer on its own branch's first-parent chain because the name was reused:
// renamed away and recreated, leaving the recorded pending range on another
// branch's history. The range is copied to the live branch whose first-parent
// chain holds the tip — widening that branch's checkpoint when it already has
// an entry — and this branch's tip is then refreshed so the hand-off runs
// once. The branch's own checkpoint is never touched, which keeps merge-base
// recovery for plain rewrites (rebase, amend — no live branch holds the old
// tip) exactly as before.
func propagateEscapedRange(
	ctx context.Context,
	root, branch, head string,
	state *BatchState,
) bool {
	own, hasOwn := state.Branches[branch]
	if !hasOwn || own.Checkpoint == "" || own.Tip == "" || own.Tip == head {
		return false
	}
	_, onChain, err := git.FirstParentDistance(ctx, root, own.Tip, head)
	if err == nil && onChain {
		return false
	}
	if err != nil {
		if _, rerr := git.ResolveSHACtx(
			ctx, root, own.Tip+"^{commit}",
		); rerr != nil {
			// The recorded tip no longer resolves: its commits are pruned and
			// nothing remains to hand off.
			state.Branches[branch] = BatchEntry{
				Checkpoint: own.Checkpoint, Tip: head,
			}
			return true
		}
	} else if _, behind, rerr := git.FirstParentDistance(
		ctx, root, head, own.Tip,
	); rerr == nil && behind {
		// head is an ancestor of the recorded tip (for example a pre-push
		// flush of an already-superseded SHA): the range is still this
		// branch's, just planned at an older boundary.
		return false
	}
	handOffRange(ctx, root, branch, own, state)
	checkpoint := clampCheckpointToDefaultBranch(ctx, root, branch, head, own.Checkpoint)
	state.Branches[branch] = BatchEntry{
		Checkpoint: checkpoint, Tip: head,
	}
	return true
}

// handOffRange copies an escaped pending range (or the newest prefix of it
// still held by another live branch) to the live branch whose first-parent
// chain contains that commit. When that branch already tracks a range, the
// checkpoint is widened only if it extends the pending distance; otherwise the
// escaped range is already covered. With no first-parent holder the range's
// content is only merge-reachable and will appear in the holder's endpoint
// diffs, so nothing is copied.
func handOffRange(
	ctx context.Context,
	root, branch string,
	own BatchEntry,
	state *BatchState,
) {
	candidates := []string{own.Tip}
	if commits, err := git.FirstParentRangeCommits(ctx, root, own.Checkpoint, own.Tip); err == nil && len(commits) > 0 {
		slices.Reverse(commits)
		candidates = commits
	}
	for _, tip := range candidates {
		holders, err := git.BranchesContaining(ctx, root, tip)
		if err != nil {
			continue
		}
		for _, holder := range holders {
			if holder == branch {
				continue
			}
			holderHead, err := git.ResolveSHACtx(ctx, root, "refs/heads/"+holder)
			if err != nil {
				continue
			}
			if _, onChain, err := git.FirstParentDistance(
				ctx, root, tip, holderHead,
			); err != nil || !onChain {
				continue
			}
			entry, exists := state.Branches[holder]
			if !exists {
				state.Branches[holder] = BatchEntry{
					Checkpoint: own.Checkpoint, Tip: tip,
				}
				return
			}
			ourPending, ourOnChain, ourErr := git.FirstParentDistance(
				ctx, root, own.Checkpoint, holderHead,
			)
			if ourErr != nil || !ourOnChain {
				return
			}
			theirPending, theirOnChain, theirErr := git.FirstParentDistance(
				ctx, root, entry.Checkpoint, holderHead,
			)
			if theirErr != nil || !theirOnChain || ourPending > theirPending {
				entry.Checkpoint = own.Checkpoint
				state.Branches[holder] = entry
			}
			return
		}
	}
}

// clampCheckpointToDefaultBranch advances checkpoint up to the merge-base with
// the default branch when rewriting history on a feature branch left the
// remembered checkpoint strictly behind commits inherited from the default
// branch.
func clampCheckpointToDefaultBranch(
	ctx context.Context, root, branch, head, checkpoint string,
) string {
	if branch == "" || head == "" || checkpoint == "" {
		return checkpoint
	}
	defaultBranch, err := gitrepo.DefaultBranch(ctx, root)
	if err != nil || defaultBranch == "" || git.IsOnBaseBranch(root, branch, defaultBranch) {
		return checkpoint
	}
	defaultBase, err := git.BranchMergeBase(ctx, root, defaultBranch, head)
	if err != nil || defaultBase == "" || defaultBase == checkpoint {
		return checkpoint
	}
	if _, onHead, err := git.FirstParentDistance(ctx, root, defaultBase, head); err != nil || !onHead {
		return checkpoint
	}
	if dist, before, err := git.FirstParentDistance(ctx, root, checkpoint, defaultBase); err == nil && before && dist > 0 {
		return defaultBase
	}
	return checkpoint
}

// checkpointBaseline returns the pending distance the branch
// already covers without adoption: its own on-chain checkpoint, the
// merge-base recovery boundary when that checkpoint is off-chain, or the
// HEAD^1 seed when it has no checkpoint. ok is false when no baseline can be
// established (unresolvable checkpoint, unrelated history); adoption is
// skipped then, because replacing the checkpoint could shrink what the
// existing recovery paths would review.
func checkpointBaseline(
	ctx context.Context, root, own, head string,
) (int, bool) {
	if own == "" {
		// Seeding at HEAD^1 leaves exactly the new commit pending.
		return 1, true
	}
	pending, onChain, err := git.FirstParentDistance(ctx, root, own, head)
	if err != nil {
		return 0, false
	}
	if onChain {
		return pending, true
	}
	mergeBase, err := git.GetMergeBase(root, own, head)
	if err != nil {
		return 0, false
	}
	pending, onChain, err = git.FirstParentDistance(ctx, root, mergeBase, head)
	if err != nil || !onChain {
		return 0, false
	}
	return pending, true
}

func planDisabledBatch(
	ctx context.Context,
	root, statePath string,
	pathErr error,
	decision Decision,
) Decision {
	if pathErr != nil {
		return decision
	}
	if _, err := os.Stat(statePath); err != nil {
		return decision
	}
	state, exists, err := LoadState(statePath)
	if err != nil || !exists {
		return decision
	}
	branch := git.GetCurrentBranch(root)
	if branch == "" {
		return decision
	}
	head, err := git.ResolveSHACtx(ctx, root, "refs/heads/"+branch)
	if err != nil {
		return decision
	}
	// A rename before batching was disabled leaves the pending range under
	// the old branch name; adoption moves it here so the drain covers it.
	checkpoint, hasCheckpoint, stateChanged, hadPending := planCommitCheckpoint(
		ctx, root, branch, head, &state,
	)
	if stateChanged {
		if err := SaveState(statePath, state); err != nil {
			return decision
		}
	}
	if !hasCheckpoint {
		return decision
	}
	decision.Track = true
	decision.ClearCheckpoint = true
	decision.HadPending = hadPending
	decision.Branch = branch
	decision.Head = head
	decision.statePath = statePath
	decision.state = state
	if checkpoint == "" {
		return decision
	}
	pending, onChain, distanceErr := git.FirstParentDistance(
		ctx, root, checkpoint, head,
	)
	switch {
	case distanceErr != nil:
		// The checkpoint cannot be interpreted right now (for example a
		// transient git failure). Keep it so the next hook run retries the
		// drain instead of silently dropping pending commits.
		decision.PreserveCheckpoint = true
	case !onChain:
		// A rebase or rewrite moved the checkpoint off the first-parent
		// chain. Drain from the last shared commit, same as enabled
		// batching, so rewritten pending commits still get one review.
		mergeBase, err := git.GetMergeBase(root, checkpoint, head)
		var commits []string
		if err == nil {
			mergeBase = clampCheckpointToDefaultBranch(ctx, root, branch, head, mergeBase)
			commits, err = git.GetRangeCommitsCtx(ctx, root, mergeBase+".."+head)
		}
		if err != nil {
			decision.PreserveCheckpoint = true
			return decision
		}
		if len(commits) > 0 {
			decision.Enabled = true
			decision.Checkpoint = mergeBase
			decision.Pending = len(commits)
		}
	case pending > 0:
		decision.Enabled = true
		decision.Checkpoint = checkpoint
		decision.Pending = pending
	}
	return decision
}

func PlanStoredBatch(
	ctx context.Context, root string, batchSize int, branch, pushedHead string,
) Decision {
	decision := Decision{Enabled: true, Track: true}
	headRef := pushedHead
	if headRef == "" {
		headRef = "refs/heads/" + branch
	}
	head, err := git.ResolveSHACtx(ctx, root, headRef)
	if err != nil {
		return decision
	}
	decision.Branch = branch
	decision.Head = head
	statePath, err := StatePath(root)
	if err != nil {
		return failOpen(
			branch, head, "resolve state path: "+err.Error(),
		)
	}
	decision.statePath = statePath
	state, exists, err := LoadState(statePath)
	if err != nil {
		return failOpenAt(
			branch, head, statePath, "load batch state: "+err.Error(),
		)
	}
	if !exists {
		return decision
	}
	decision.state = state
	checkpoint, hasCheckpoint, stateChanged, _ := resolveCheckpoint(
		ctx, root, branch, head, &state, orphanedBatchEntries(ctx, root, branch, state),
	)
	if stateChanged {
		if err := SaveState(statePath, state); err != nil {
			return failOpenWithState(
				branch, head, statePath,
				"update batch state: "+err.Error(), state,
			)
		}
		decision.state = state
	}
	if !hasCheckpoint || checkpoint == "" {
		return decision
	}
	pending, onChain, err := git.FirstParentDistance(ctx, root, checkpoint, head)
	if err != nil {
		if _, resolveErr := git.ResolveSHACtx(
			ctx, root, checkpoint+"^{commit}",
		); resolveErr == nil {
			return recoverOffChain(
				ctx, root, branch, head, checkpoint, statePath,
				"count first-parent commits: "+err.Error(), state,
			)
		}
		return failOpenWithState(
			branch, head, statePath,
			"count first-parent commits: "+err.Error(), state,
		)
	}
	if !onChain {
		return recoverOffChain(
			ctx, root, branch, head, checkpoint, statePath,
			"checkpoint is not on branch first-parent chain", state,
		)
	}
	if pending == 0 {
		return decision
	}
	decision.Ready = pending >= batchSize
	decision.Checkpoint = checkpoint
	decision.Pending = pending
	return decision
}

// PushedAncestorBranches returns stored batch branches, mapped to the
// last commit each shares with a pushed head, when that boundary sits past
// the branch's checkpoint. A push carries every unpushed ancestor commit, so
// a branch created from a parent mid-batch (even partway into the pending
// range) pushes those inherited commits although only the child ref is
// updated; the parent's range must flush through the shared boundary, with
// later parent commits staying pending. Entries whose branch name no longer
// resolves fall back to their recorded tip, so a tag or SHA push carrying a
// renamed branch's pending commits still flushes them. The state read is lock-free: each
// returned branch is re-planned under the batch lock by its own flush
// invocation, which no-ops when nothing is pending.
func PushedAncestorBranches(
	ctx context.Context,
	root string,
	pushedBranches map[string]string,
	pushedHeads map[string]struct{},
) map[string]string {
	statePath, err := StatePath(root)
	if err != nil {
		return nil
	}
	state, exists, err := LoadState(statePath)
	if err != nil || !exists {
		return nil
	}
	ancestors := make(map[string]string)
	for savedBranch, entry := range state.Branches {
		checkpoint := entry.Checkpoint
		if checkpoint == "" {
			continue
		}
		tips := flushCandidateTips(ctx, root, savedBranch, entry, pushedBranches)
		carried := ""
		carriedPending := 0
		for _, tip := range tips {
			for head := range pushedHeads {
				boundary, err := git.GetMergeBase(root, tip, head)
				if err != nil || boundary == "" {
					continue
				}
				// A merge base reachable from the tip only through a second
				// parent is side history a merge brought in, not part of this
				// branch's pending range. Flushing there would advance the
				// checkpoint off the first-parent chain and strand the merge
				// commit once the branch name goes away.
				if _, onTipChain, err := git.FirstParentDistance(
					ctx, root, boundary, tip,
				); err != nil || !onTipChain {
					continue
				}
				pending, onChain, err := git.FirstParentDistance(
					ctx, root, checkpoint, boundary,
				)
				if err != nil || !onChain || pending <= carriedPending {
					continue
				}
				carried = boundary
				carriedPending = pending
			}
		}
		if carried != "" {
			ancestors[savedBranch] = carried
		}
	}
	return ancestors
}

// flushCandidateTips returns the range ends a saved entry can flush through.
// A live branch contributes its ref tip (unless the push already flushes it
// by name) plus its recorded tip when that sits on abandoned history — a
// branch reset or recreated onto divergent history keeps its pending range
// only in the entry, and a tag, SHA, or child push can still carry those
// commits out. A gone name contributes its recorded tip, unless a pushed
// branch's own flush will adopt the range and keep live-branch attribution.
func flushCandidateTips(
	ctx context.Context,
	root, savedBranch string,
	entry BatchEntry,
	pushedBranches map[string]string,
) []string {
	_, isPushed := pushedBranches[savedBranch]
	liveTip, err := git.ResolveSHACtx(ctx, root, "refs/heads/"+savedBranch)
	if err != nil {
		if entry.Tip == "" {
			return nil
		}
		if _, err := git.ResolveSHACtx(
			ctx, root, entry.Tip+"^{commit}",
		); err != nil {
			return nil
		}
		if tipOnAnyChain(ctx, root, entry.Tip, pushedBranches) {
			return nil
		}
		return []string{entry.Tip}
	}
	var tips []string
	if !isPushed {
		tips = append(tips, liveTip)
	}
	if entry.Tip != "" && entry.Tip != liveTip {
		_, onChain, err := git.FirstParentDistance(ctx, root, entry.Tip, liveTip)
		abandoned := err == nil && !onChain
		if err != nil {
			// Unrelated histories make the distance check fail rather than
			// answer off-chain. A tip that still resolves is a recorded
			// range on abandoned history, same as related divergence.
			_, rerr := git.ResolveSHACtx(ctx, root, entry.Tip+"^{commit}")
			abandoned = rerr == nil
		}
		if abandoned {
			tips = append(tips, entry.Tip)
		}
	}
	return tips
}

func tipOnAnyChain(
	ctx context.Context,
	root, tip string,
	heads map[string]string,
) bool {
	for _, head := range heads {
		_, onChain, err := git.FirstParentDistance(ctx, root, tip, head)
		if err == nil && onChain {
			return true
		}
	}
	return false
}

func failOpen(branch, head, reason string) Decision {
	return failOpenAt(branch, head, "", reason)
}

func failOpenAt(
	branch, head, statePath, reason string,
) Decision {
	return Decision{
		Enabled:   true,
		Track:     true,
		Ready:     true,
		Branch:    branch,
		Head:      head,
		Reason:    reason,
		statePath: statePath,
	}
}

func failOpenWithState(
	branch, head, statePath, reason string,
	state BatchState,
) Decision {
	decision := failOpenAt(branch, head, statePath, reason)
	decision.PreserveCheckpoint = state.Branches[branch].Checkpoint != ""
	decision.state = state
	return decision
}

// recoverOffChain handles a checkpoint that is no longer on the
// branch's first-parent chain (typically after a rebase or history rewrite).
// It reviews everything from the last shared commit so pending work is never
// silently skipped, at the cost of possibly re-reviewing rewritten commits.
func recoverOffChain(
	ctx context.Context, root, branch, head, checkpoint, statePath, reason string,
	state BatchState,
) Decision {
	mergeBase, err := git.GetMergeBase(root, checkpoint, head)
	var commits []string
	if err != nil {
		commits, err = git.GetRangeCommitsCtx(ctx, root, head)
		if err == nil && len(commits) > 0 {
			mergeBase = commits[0] + "^"
			reason += "; merge-base unavailable, recovering from root"
		}
	} else {
		mergeBase = clampCheckpointToDefaultBranch(ctx, root, branch, head, mergeBase)
		commits, err = git.GetRangeCommitsCtx(ctx, root, mergeBase+".."+head)
	}
	if err != nil || len(commits) == 0 {
		if err == nil {
			err = fmt.Errorf("recovery range contains no commits")
		}
		return failOpenWithState(
			branch, head, statePath,
			reason+"; validate recovery range: "+err.Error(), state,
		)
	}
	decision := failOpenAt(branch, head, statePath, reason)
	decision.Checkpoint = mergeBase
	decision.Pending = len(commits)
	decision.state = state
	return decision
}

func AdvanceBatch(
	ctx context.Context, root string, decision Decision,
) error {
	if !decision.Track || decision.Branch == "" ||
		decision.Head == "" || decision.statePath == "" {
		return nil
	}
	if decision.PreserveCheckpoint {
		return nil
	}
	state := decision.state
	if state.Branches == nil {
		state.Branches = make(map[string]BatchEntry)
	}
	if decision.ClearCheckpoint {
		delete(state.Branches, decision.Branch)
		return SaveState(decision.statePath, state)
	}
	entry := BatchEntry{
		Checkpoint: decision.Head, Tip: decision.Head,
	}
	// A flush at an older boundary reviews only part of the range. Keep a
	// recorded tip that is still ahead of the new checkpoint, so the
	// remainder stays flushable — a tag or SHA push of the original tip must
	// still see it pending.
	if prior := state.Branches[decision.Branch]; prior.Tip != "" &&
		prior.Tip != decision.Head {
		if _, behind, err := git.FirstParentDistance(
			ctx, root, decision.Head, prior.Tip,
		); err == nil && behind {
			entry.Tip = prior.Tip
		}
	}
	state.Branches[decision.Branch] = entry
	return SaveState(decision.statePath, state)
}

// RebaseBatchResult describes the current branch's batch state after
// reconciling a rebase in post-rewrite.
type RebaseBatchResult struct {
	Branch           string
	Head             string
	Checkpoint       string
	Pending          int
	Reconciled       bool
	UncoveredCommits []string
	Decision         Decision
}

// ReconcileRebase updates stored post-commit batch state after a rebase so
// pending commits survive rebases and rename+rebase combinations, and keeps
// the checkpoint ahead of commits inherited from the default branch. When
// trackNew is true (batching or quiet period enabled), unreviewedCommits that
// can be represented on HEAD's first-parent chain seed or extend the pending
// range, while commits that cannot be represented in branch state (detached
// HEAD, root rewrites, or merge side-branch commits) are returned in
// UncoveredCommits for immediate enqueueing. The caller must hold the batch
// lock.
func ReconcileRebase(
	ctx context.Context,
	root string,
	pairs [][2]string,
	cleanRemapped map[string]bool,
	unreviewedCommits []string,
	trackNew bool,
) (RebaseBatchResult, error) {
	branch := git.GetCurrentBranch(root)
	if branch == "" {
		if trackNew && len(unreviewedCommits) > 0 {
			return RebaseBatchResult{UncoveredCommits: slices.Clone(unreviewedCommits)}, nil
		}
		return RebaseBatchResult{}, nil
	}
	head, err := git.ResolveSHACtx(ctx, root, "refs/heads/"+branch)
	if err != nil || head == "" {
		if trackNew && len(unreviewedCommits) > 0 {
			return RebaseBatchResult{UncoveredCommits: slices.Clone(unreviewedCommits)}, nil
		}
		return RebaseBatchResult{}, nil
	}
	statePath, err := StatePath(root)
	if err != nil {
		return RebaseBatchResult{}, err
	}
	state, exists, err := LoadState(statePath)
	if err != nil {
		return RebaseBatchResult{}, err
	}
	if !exists && (!trackNew || len(unreviewedCommits) == 0) {
		return RebaseBatchResult{}, nil
	}
	// If the branch entry already records head (for example, post-commit ran
	// right before a legacy post-rewrite hook on commit --amend), leave it
	// untouched.
	if own, ok := state.Branches[branch]; ok && own.Tip == head {
		return RebaseBatchResult{}, nil
	}

	pairMap := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		pairMap[pair[0]] = pair[1]
	}

	bestCP := ""
	bestPending := -1
	consider := func(cp string) {
		if cp == "" {
			return
		}
		cp = clampCheckpointToDefaultBranch(ctx, root, branch, head, cp)
		pending, onChain, err := git.FirstParentDistance(ctx, root, cp, head)
		if err != nil || !onChain {
			return
		}
		if pending > bestPending {
			bestCP = cp
			bestPending = pending
		}
	}

	matchedAny := false
	if own, ok := state.Branches[branch]; ok && own.Checkpoint != "" {
		if cp, matched, _ := remapBatchCheckpoint(ctx, root, head, own, pairMap, cleanRemapped, false); matched {
			consider(cp)
			matchedAny = true
		} else {
			// Branch's own checkpoint may already be on-chain (e.g. partial rebase
			// above checkpoint) or need default-branch clamping.
			consider(own.Checkpoint)
			matchedAny = bestCP != ""
		}
	}

	var adoptedOrphans []string
	for name, entry := range orphanedBatchEntries(ctx, root, branch, state) {
		if cp, matched, tipCovered := remapBatchCheckpoint(ctx, root, head, entry, pairMap, cleanRemapped, true); matched {
			consider(cp)
			if tipCovered {
				adoptedOrphans = append(adoptedOrphans, name)
			}
			matchedAny = true
			continue
		}
		if entry.Tip != "" {
			if _, onChain, err := git.FirstParentDistance(ctx, root, entry.Tip, head); err == nil && onChain {
				consider(entry.Checkpoint)
				adoptedOrphans = append(adoptedOrphans, name)
				matchedAny = true
			}
		}
	}

	var uncovered []string
	if trackNew && len(unreviewedCommits) > 0 {
		for _, sha := range unreviewedCommits {
			_, onChain, chainErr := git.FirstParentDistance(ctx, root, sha, head)
			if chainErr != nil || !onChain {
				uncovered = append(uncovered, sha)
				continue
			}
			parent, err := git.ResolveSHACtx(ctx, root, sha+"^1")
			if err != nil || parent == "" {
				// Root commit has no parent to anchor a checkpoint range.
				uncovered = append(uncovered, sha)
				continue
			}
			before := bestCP
			consider(parent)
			if bestCP != "" {
				matchedAny = true
			} else if before == "" {
				uncovered = append(uncovered, sha)
			}
		}
	}

	if !matchedAny || bestCP == "" {
		return RebaseBatchResult{UncoveredCommits: uncovered}, nil
	}

	for _, name := range adoptedOrphans {
		delete(state.Branches, name)
	}
	state.Branches[branch] = BatchEntry{Checkpoint: bestCP, Tip: head}
	if err := SaveState(statePath, state); err != nil {
		return RebaseBatchResult{}, err
	}
	return RebaseBatchResult{
		Branch:           branch,
		Head:             head,
		Checkpoint:       bestCP,
		Pending:          bestPending,
		Reconciled:       true,
		UncoveredCommits: uncovered,
		Decision: Decision{
			Enabled:    true,
			Track:      true,
			Branch:     branch,
			Head:       head,
			Checkpoint: bestCP,
			Pending:    bestPending,
			statePath:  statePath,
			state:      state,
		},
	}, nil
}

// remapBatchCheckpoint maps entry's pending range (Checkpoint, Tip] onto head's
// first-parent chain. It maps ALL pending commits into the new order so
// reordering commits (including moving one before a rewritten checkpoint) never
// drops pending reviews. When requirePendingMatch is true (used for orphaned
// renamed branches), a match requires at least one pending commit in
// (Checkpoint, Tip] to land on head rather than matching a shared Checkpoint
// alone. tipCovered reports whether entry.Tip itself landed on head.
func remapBatchCheckpoint(
	ctx context.Context,
	root, head string,
	entry BatchEntry,
	pairMap map[string]string,
	cleanRemapped map[string]bool,
	requirePendingMatch bool,
) (checkpoint string, matched bool, tipCovered bool) {
	bestCP := ""
	bestDist := -1
	considerCP := func(cp string) {
		if cp == "" {
			return
		}
		dist, onChain, err := git.FirstParentDistance(ctx, root, cp, head)
		if err != nil || !onChain {
			return
		}
		if dist > bestDist {
			bestDist = dist
			bestCP = cp
		}
	}

	pendingMatched := false
	if entry.Tip != "" {
		if newTip, ok := pairMap[entry.Tip]; ok {
			if _, onChain, err := git.FirstParentDistance(ctx, root, newTip, head); err == nil && onChain {
				tipCovered = true
				pendingMatched = true
			}
		} else if _, onChain, err := git.FirstParentDistance(ctx, root, entry.Tip, head); err == nil && onChain {
			tipCovered = true
			pendingMatched = true
		}

		oldCommits, err := git.FirstParentRangeCommits(ctx, root, entry.Checkpoint, entry.Tip)
		if err == nil && len(oldCommits) > 0 {
			for _, oldSHA := range oldCommits {
				targetSHA := oldSHA
				if mapped, ok := pairMap[oldSHA]; ok {
					targetSHA = mapped
				}
				if _, onChain, err := git.FirstParentDistance(ctx, root, targetSHA, head); err != nil || !onChain {
					continue
				}
				pendingMatched = true
				if parent, err := git.ResolveSHACtx(ctx, root, targetSHA+"^1"); err == nil && parent != "" {
					considerCP(parent)
				}
			}
		} else if newTip, ok := pairMap[entry.Tip]; ok {
			if _, onChain, err := git.FirstParentDistance(ctx, root, newTip, head); err == nil && onChain {
				if parent, err := git.ResolveSHACtx(ctx, root, newTip+"^1"); err == nil && parent != "" {
					considerCP(parent)
				} else {
					considerCP(entry.Checkpoint)
				}
			}
		}
	}

	checkpointMatched := false
	if newCP, ok := pairMap[entry.Checkpoint]; ok {
		if _, onChain, err := git.FirstParentDistance(ctx, root, newCP, head); err == nil && onChain {
			checkpointMatched = true
			if !cleanRemapped[newCP] {
				if parent, err := git.ResolveSHACtx(ctx, root, newCP+"^1"); err == nil && parent != "" {
					considerCP(parent)
				} else {
					considerCP(newCP)
				}
			} else {
				considerCP(newCP)
			}
		}
	} else if pendingMatched {
		considerCP(entry.Checkpoint)
	}

	if requirePendingMatch && !pendingMatched {
		return "", false, false
	}
	if !pendingMatched && !checkpointMatched {
		return "", false, false
	}
	if bestCP == "" {
		return "", false, false
	}
	return bestCP, true, tipCovered
}

// RememberFailed records head, the commit a failed immediate review
// targeted on branch, as pending: a range from head's parent through head. The
// next hook run drains that range together with its own commit, and a push
// flushes it, so a commit the daemon could not accept still gets a review.
// Another hook may have recorded a range for the branch first, so head merges
// into it, keeping the earlier checkpoint and the later tip on the same
// history. It reports whether the pending range now covers head; a range from
// other history is left alone and does not. The caller must hold the batch
// lock. A root commit has no parent to anchor the range. If the daemon queued
// the commit but its reply was lost, the commit is reviewed again with the
// next range; a redundant review is the cost of never dropping one.
func RememberFailed(ctx context.Context, root, branch, head string) (bool, error) {
	checkpoint, err := git.ResolveSHACtx(ctx, root, head+"^1")
	if err != nil {
		return false, nil
	}
	statePath, err := StatePath(root)
	if err != nil {
		return false, err
	}
	state, _, err := LoadState(statePath)
	if err != nil {
		return false, err
	}
	entry, pending := state.Branches[branch]
	if !pending {
		entry = BatchEntry{Checkpoint: checkpoint, Tip: head}
	} else {
		// onChain reports whether from is on to's first-parent chain.
		onChain := func(from, to string) bool {
			_, on, err := git.FirstParentDistance(ctx, root, from, to)
			return err == nil && on
		}
		merged := entry
		if merged.Checkpoint != "" && onChain(checkpoint, merged.Checkpoint) {
			merged.Checkpoint = checkpoint
		}
		if merged.Tip == "" || onChain(merged.Tip, head) {
			merged.Tip = head
		}
		if (merged.Checkpoint != "" && !onChain(merged.Checkpoint, checkpoint)) ||
			!onChain(head, merged.Tip) {
			return false, nil
		}
		if merged == entry {
			return true, nil
		}
		entry = merged
	}
	state.Branches[branch] = entry
	if err := SaveState(statePath, state); err != nil {
		return false, err
	}
	return true, nil
}

// ExtendPendingTip records decision.Head as the pending range's tip after the
// daemon failed to queue that range, keeping the checkpoint. Batching already
// records each new tip while planning, but draining a range with batching off
// does not, so without this a push that carries the newer commits only by tag
// or a renamed branch would flush the range through the older tip alone. A
// recorded tip that is not an ancestor of the head belongs to other history
// and is left alone. The caller must hold the batch lock.
func ExtendPendingTip(
	ctx context.Context, root string, decision Decision,
) error {
	if decision.statePath == "" || decision.Branch == "" || decision.Head == "" {
		return nil
	}
	state := decision.state
	entry, ok := state.Branches[decision.Branch]
	if !ok || entry.Tip == decision.Head {
		return nil
	}
	if entry.Tip != "" {
		_, onChain, err := git.FirstParentDistance(ctx, root, entry.Tip, decision.Head)
		if err != nil || !onChain {
			return err
		}
	}
	entry.Tip = decision.Head
	state.Branches[decision.Branch] = entry
	return SaveState(decision.statePath, state)
}
