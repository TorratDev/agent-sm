package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Publish levels (SM_PUBLISH). Default "" stops at a local, staged branch.
//
//	"pr":    commit, rebase, re-check, push, open a draft PR, post findings and verdict.
//	"merge": also mark the PR ready, wait for checks, squash-merge it (the old "merge on PASS").
const (
	levelNone  = ""
	levelPR    = "pr"
	levelMerge = "merge"
)

func attribution() (string, string) {
	return "pi <noreply@pi.dev>", "Generated with pi via agent-sm."
}

func gh(r *Run, args ...string) (string, bool) {
	out, err := r.Sh(r.Ctx.Repo, "gh", args...)
	if err != nil {
		r.Event(map[string]any{"event": "publish-error", "cmd": "gh " + strings.Join(args[:min(len(args), 3)], " "), "out": tail(out, 500)})
	}
	return strings.TrimSpace(out), err == nil
}

func git(r *Run, args ...string) (string, bool) {
	out, err := r.Sh(r.Ctx.Repo, "git", args...)
	if err != nil {
		r.Event(map[string]any{"event": "publish-error", "cmd": "git " + strings.Join(args[:min(len(args), 2)], " "), "out": tail(out, 500)})
	}
	return strings.TrimSpace(out), err == nil
}

// publish delivers a reviewed branch. Every failure is the Fail outcome (errored exit);
// the local branch is left as it is.
func publish(r *Run) Out {
	c := r.Ctx
	if c.Level == levelNone {
		return Ok
	}
	if r.Root.Err() != nil {
		return Cancelled
	}
	if err := checkRunBranch(r); err != nil {
		r.Event(map[string]any{"event": "publish-error", "err": err.Error()})
		return Fail
	}
	if why := handledElsewhere(r); why != "" {
		r.Event(map[string]any{"event": "publish", "stop": why})
		return Blocked
	}

	// Fail closed: staged tree must match the reviewed candidate tree before commit/push.
	var reviewedTree, candidateTree, diffArtifact, diffHash string
	var reReviewCycles int
	r.recordMu.RLock()
	if r.Record != nil {
		reviewedTree = r.Record.ReviewedTree
		candidateTree = r.Record.CandidateTree
		diffArtifact = r.Record.DiffArtifact
		diffHash = r.Record.DiffHash
		if v, ok := r.Record.Annotations["re_review_cycles"].(int); ok {
			reReviewCycles = v
		} else if v, ok := r.Record.Annotations["re_review_cycles"].(float64); ok {
			reReviewCycles = int(v)
		}
	}
	r.recordMu.RUnlock()

	if reviewedTree == "" || candidateTree == "" || reviewedTree != candidateTree {
		r.Event(map[string]any{"event": "publish-error", "err": "missing or mismatched reviewed_tree",
			"reviewed_tree": reviewedTree, "candidate_tree": candidateTree})
		_ = r.UpdateRecord(func(rec *RunRecord) {
			if rec.Annotations == nil {
				rec.Annotations = map[string]any{}
			}
			rec.Annotations["publish_tree_mismatch"] = true
		})
		return Fail
	}
	stagedTree, ok := git(r, "write-tree")
	if !ok || stagedTree != reviewedTree {
		r.Event(map[string]any{"event": "publish-error", "err": "staged tree does not match reviewed_tree",
			"staged_tree": stagedTree, "reviewed_tree": reviewedTree})
		_ = r.UpdateRecord(func(rec *RunRecord) {
			if rec.Annotations == nil {
				rec.Annotations = map[string]any{}
			}
			rec.Annotations["publish_tree_mismatch"] = true
		})
		return Fail
	}
	if diffArtifact != "" {
		if err := verifyDiffArtifact(r.scratchDir, diffArtifact, diffHash); err != nil {
			r.Event(map[string]any{"event": "publish-error", "err": "diff artifact verification failed: " + err.Error()})
			_ = r.UpdateRecord(func(rec *RunRecord) {
				if rec.Annotations == nil {
					rec.Annotations = map[string]any{}
				}
				rec.Annotations["diff_artifact_tampered"] = true
			})
			return Fail
		}
	}

	if _, clean := r.Sh(c.Repo, "git", "diff", "--cached", "--quiet"); clean == nil {
		// The reviewer passed an empty diff, e.g. the work is already merged: nothing to deliver.
		// Blocked, not Fail, so the run ends gave-up with the evidence posted, not errored.
		r.Event(map[string]any{"event": "publish", "stop": "nothing staged: no change to deliver"})
		return Blocked
	}
	var existingPR string
	r.recordMu.RLock()
	if r.Record != nil {
		existingPR = r.Record.PR
	}
	r.recordMu.RUnlock()
	if c.PR == "" && existingPR != "" {
		c.PR = existingPR
	}
	if c.IsRevision && c.PR != "" {
		return publishUpdate(r, reviewedTree)
	}
	return publishNew(r, reviewedTree, reReviewCycles)
}

func publishNew(r *Run, reviewedTree string, reReviewCycles int) Out {
	c := r.Ctx
	n := strconv.Itoa(c.Issue)
	branch := c.Branch
	author, footer := attribution()
	msg := fmt.Sprintf("%s (#%d)\n\nCo-authored-by: %s", c.Title, c.Issue, author)
	if _, ok := git(r, "commit", "-q", "-m", msg); !ok {
		return Fail
	}
	commitSHA, _ := git(r, "rev-parse", "HEAD")
	c.CommitSHA = commitSHA
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.CommitSHA = commitSHA
	})
	r.Event(map[string]any{"event": "commit", "commit": commitSHA, "tree": reviewedTree, "branch": branch})

	// Rebase onto the latest base branch and rerun the checks before pushing.
	base := c.Base
	if base == "" {
		base = baseBranch(r.Profile)
	}
	if strings.HasPrefix(base, "origin/") {
		if _, ok := git(r, "fetch", "--", "origin", strings.TrimPrefix(base, "origin/")); !ok {
			return Fail
		}
	}
	before, _ := git(r, "rev-parse", "HEAD")
	if _, ok := git(r, "rebase", base); !ok && !resolveConflicts(r) {
		git(r, "rebase", "--abort")
		if r.Root.Err() != nil {
			return Cancelled
		}
		return Fail
	}
	newBaseSHA, _ := git(r, "rev-parse", base)
	afterSHA, _ := git(r, "rev-parse", "HEAD")
	afterTree, _ := git(r, "rev-parse", "HEAD^{tree}")
	if afterTree != reviewedTree {
		if reReviewCycles >= 2 {
			r.Event(map[string]any{"event": "publish-error", "err": "rebase tree changed too many times; aborting re-review loop",
				"old_tree": reviewedTree, "new_tree": afterTree})
			return Fail
		}
		resetTarget := newBaseSHA
		if resetTarget == "" {
			resetTarget = "HEAD~1"
		}
		if _, ok := git(r, "reset", "--mixed", resetTarget); !ok {
			return Fail
		}
		c.Feedback = fmt.Sprintf("rebase onto %s changed the tree (%s -> %s); re-check and re-review required", base, reviewedTree, afterTree)
		c.CommitSHA = ""
		_ = r.UpdateRecord(func(rec *RunRecord) {
			rec.CandidateTree = ""
			rec.ReviewedTree = ""
			rec.DiffArtifact = ""
			rec.DiffHash = ""
			rec.PRHead = ""
			rec.CommitSHA = ""
			if rec.Annotations == nil {
				rec.Annotations = map[string]any{}
			}
			rec.Annotations["needs_re_review"] = true
			rec.Annotations["rebase_tree_changed"] = true
			rec.Annotations["re_review_cycles"] = reReviewCycles + 1
		})
		r.Event(map[string]any{"event": "re-review-required", "old_tree": reviewedTree, "new_tree": afterTree, "base_sha": newBaseSHA})
		return ReReview
	}
	if afterSHA != before {
		if !runChecks(r) {
			r.Event(map[string]any{"event": "publish-error", "err": "checks failed after rebase", "feedback": tail(c.Feedback, 500)})
			return Fail
		}
		if status, ok := git(r, "status", "--porcelain"); !ok || status != "" {
			r.Event(map[string]any{"event": "publish-error", "err": "checks changed the rebased worktree"})
			return Fail
		}
		if curTree, ok := git(r, "rev-parse", "HEAD^{tree}"); !ok || curTree != reviewedTree {
			r.Event(map[string]any{"event": "publish-error", "err": "checks changed the rebased tree", "tree": curTree, "reviewed_tree": reviewedTree})
			return Fail
		}
	}
	// Create only: a branch pushed by another run must never be overwritten.
	if _, ok := git(r, "push", "--force-with-lease=refs/heads/"+branch+":", "-u", "origin", branch); !ok {
		return Fail
	}
	prHead, _ := git(r, "rev-parse", "HEAD")
	c.CommitSHA = prHead
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.PRHead = prHead
		rec.CommitSHA = prHead
	})
	r.Event(map[string]any{"event": "pushed", "branch": branch, "commit": prHead, "pr_head": prHead, "tree": reviewedTree})

	prBody := fmt.Sprintf("Close #%d\n\n%s\n\n%s", c.Issue, c.Summary, footer)
	title := c.Title
	if c.JiraKey != "" && !jiraTitleKey(title, c.JiraKey) {
		title = c.JiraKey + " " + title
	}
	url, ok := gh(r, "pr", "create", "--draft", "--base", strings.TrimPrefix(base, "origin/"), "--head", branch, "--title", title, "--body", prBody)
	if !ok {
		return Fail
	}
	pr := url[strings.LastIndex(url, "/")+1:]
	c.PR = pr
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.PR = pr
	})
	r.Event(map[string]any{"event": "pr-opened", "url": url, "commit": prHead})
	if r.Profile.Management.Mode == "service" {
		number, err := strconv.Atoi(pr)
		if err != nil || number <= 0 {
			c.ManagementError = "invalid created PR identity"
			return Fail
		}
		if err := manageRun(r, false, number, "PR: "+url+"\nPASS: "+c.Verdict+"\n"+c.Evidence, false); err != nil {
			return Fail
		}
	}

	if r.Profile.Management.Mode != "service" {
		if c.PointsDerived && len(c.Points) > 0 { // the planner derived the points: post them on the issue
			f := filepath.Join(c.Scratch, "points.md")
			if writeFileAtomic(f, []byte("Derived points:\n\n- "+strings.Join(c.Points, "\n- ")), privateFileMode) == nil {
				gh(r, "issue", "comment", n, "--body-file", f)
			}
		}
		if c.Evidence != "" { // the investigator's findings, for later readers of the issue
			f := filepath.Join(c.Scratch, "findings.md")
			if writeFileAtomic(f, []byte(c.Evidence), privateFileMode) == nil {
				gh(r, "issue", "comment", n, "--body-file", f)
			}
		}
		gh(r, "pr", "comment", pr, "--body", "PASS: "+c.Verdict)
	}

	if c.Level != levelMerge {
		return Ok
	}
	return mergePR(r, pr, prHead)
}

func publishUpdate(r *Run, reviewedTree string) Out {
	c := r.Ctx
	branch := c.Branch
	pr := c.PR

	// Fetch remote head and fail closed on unexpected divergence from recorded PRHead.
	if _, ok := git(r, "fetch", "--", "origin", branch); !ok {
		return Fail
	}
	remoteHead, remoteOK := git(r, "rev-parse", "refs/remotes/origin/"+branch)
	var recordedPRHead string
	r.recordMu.RLock()
	if r.Record != nil {
		recordedPRHead = r.Record.PRHead
	}
	r.recordMu.RUnlock()
	if recordedPRHead == "" {
		recordedPRHead = c.CommitSHA
	}
	if recordedPRHead != "" && (!remoteOK || remoteHead != recordedPRHead) {
		r.Event(map[string]any{
			"event":            "publish-error",
			"err":              "remote branch diverged from recorded pr_head",
			"expected_pr_head": recordedPRHead,
			"actual_pr_head":   remoteHead,
		})
		_ = r.UpdateRecord(func(rec *RunRecord) {
			if rec.Annotations == nil {
				rec.Annotations = map[string]any{}
			}
			rec.Annotations["remote_diverged"] = true
		})
		return Fail
	}
	if remoteOK && remoteHead != "" {
		if _, err := r.Sh(c.Repo, "git", "merge-base", "--is-ancestor", remoteHead, "HEAD"); err != nil {
			r.Event(map[string]any{
				"event":          "publish-error",
				"err":            "local branch is not a fast-forward of remote head",
				"remote_pr_head": remoteHead,
			})
			return Fail
		}
	}

	// Prefer appending a commit / fast-forward rather than destructive automatic rebase.
	author, footer := attribution()
	msg := fmt.Sprintf("%s (#%d)\n\nCo-authored-by: %s", c.Title, c.Issue, author)
	if _, ok := git(r, "commit", "-q", "-m", msg); !ok {
		return Fail
	}
	prHead, _ := git(r, "rev-parse", "HEAD")
	c.CommitSHA = prHead
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.CommitSHA = prHead
	})
	r.Event(map[string]any{"event": "commit", "commit": prHead, "tree": reviewedTree, "branch": branch})

	expectedOID := remoteHead
	if expectedOID == "" {
		expectedOID = recordedPRHead
	}
	leaseArg := "refs/heads/" + branch + ":" + expectedOID
	if _, ok := git(r, "push", "--force-with-lease="+leaseArg, "origin", branch); !ok {
		return Fail
	}
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.PRHead = prHead
		rec.CommitSHA = prHead
	})
	r.Event(map[string]any{"event": "pushed", "branch": branch, "commit": prHead, "pr_head": prHead, "tree": reviewedTree})

	prBody := fmt.Sprintf("Close #%d\n\n%s\n\n%s", c.Issue, c.Summary, footer)
	title := c.Title
	if c.JiraKey != "" && !jiraTitleKey(title, c.JiraKey) {
		title = c.JiraKey + " " + title
	}
	if _, ok := gh(r, "pr", "edit", pr, "--title", title, "--body", prBody); !ok {
		return Fail
	}
	if r.Profile.Management.Mode == "service" {
		number, err := strconv.Atoi(pr)
		if err != nil || number <= 0 {
			c.ManagementError = "invalid PR identity"
			return Fail
		}
		if err := manageRun(r, false, number, "PR #"+pr+" updated ("+shortSHA(prHead)+")\nPASS: "+c.Verdict+"\n"+c.Evidence, false); err != nil {
			return Fail
		}
	} else {
		gh(r, "pr", "comment", pr, "--body", fmt.Sprintf("Revision pushed (%s): PASS: %s", shortSHA(prHead), c.Verdict))
	}
	r.Event(map[string]any{"event": "pr-updated", "pr": pr, "commit": prHead})

	reconcileFollowUps(r, pr, prHead)

	if c.Level != levelMerge {
		return Ok
	}
	return mergePR(r, pr, prHead)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func reconcileFollowUps(r *Run, pr, commitSHA string) {
	c := r.Ctx
	if c.Partial {
		return
	}
	var followUps []string
	r.recordMu.RLock()
	if r.Record != nil {
		followUps = append([]string(nil), r.Record.FollowUps...)
	}
	r.recordMu.RUnlock()
	if len(followUps) == 0 {
		return
	}
	var reconciled, remaining []string
	for _, fu := range followUps {
		num := fu
		if idx := strings.LastIndex(fu, "/"); idx >= 0 {
			num = fu[idx+1:]
		}
		num = strings.TrimSpace(num)
		if num == "" {
			continue
		}
		comment := fmt.Sprintf("Completed in PR #%s (%s) during revision.", pr, shortSHA(commitSHA))
		if _, ok := gh(r, "issue", "close", num, "--comment", comment); ok {
			reconciled = append(reconciled, fu)
			r.Event(map[string]any{"event": "follow-up-reconciled", "url": fu, "pr": pr, "commit": commitSHA})
		} else {
			remaining = append(remaining, fu)
		}
	}
	if len(reconciled) > 0 {
		_ = r.UpdateRecord(func(rec *RunRecord) {
			rec.FollowUps = remaining
			if rec.Annotations == nil {
				rec.Annotations = map[string]any{}
			}
			rec.Annotations["reconciled_follow_ups"] = reconciled
		})
	}
}

func mergePR(r *Run, pr, prHead string) Out {
	c := r.Ctx
	if _, ok := gh(r, "pr", "ready", pr); !ok {
		return Fail
	}
	// shortcut: --watch has no timeout; main has no required checks, so "no checks" passes.
	if out, ok := gh(r, "pr", "checks", pr, "--watch"); !ok && !strings.Contains(out, "no checks reported") {
		return Fail
	}
	gh(r, "pr", "merge", pr, "--squash", "--delete-branch") // local branch delete can fail in a worktree
	if st, _ := gh(r, "pr", "view", pr, "--json", "state", "--jq", ".state"); st != "MERGED" {
		return Fail
	}
	c.Merged = true
	r.Event(map[string]any{"event": "merged", "pr": pr, "commit": prHead, "note": "the worktree is left in place: remove it with git worktree remove"})
	return Ok
}

// conflictMarkerExpr matches every git conflict marker, including the diff3 ancestor marker.
const conflictMarkerExpr = `^(<<<<<<<|=======|\|\|\|\|\|\|\||>>>>>>>)( |\r?$)`

type fileState struct {
	exists bool
	sum    [32]byte
}

// worktreeSnapshot records the change state and content hash of every dirty path.
func worktreeSnapshot(c *Ctx) (map[string]fileState, error) {
	paths, err := worktreePaths(c)
	if err != nil {
		return nil, err
	}
	states := map[string]fileState{}
	for p := range paths {
		b, err := os.ReadFile(filepath.Join(c.Repo, filepath.FromSlash(p)))
		if err != nil {
			states[p] = fileState{}
			continue
		}
		states[p] = fileState{exists: true, sum: sha256.Sum256(b)}
	}
	return states, nil
}

// resolveConflicts hands a stopped rebase's conflicts to the resolve agent, stages its
// edits and continues, until the rebase ends. false leaves the rebase for the caller to abort.
// The caller reruns the checks on the result, so a bad merge still fails publish.
func resolveConflicts(r *Run) bool {
	c := r.Ctx
	for range 3 { // one conflict stop per rebased commit; publish rebases one or a few
		snap := r.Budget.Snapshot()
		if snap.Exhausted() {
			r.Event(map[string]any{"event": "publish-error", "err": "rebase conflict not resolved: run budget reached",
				"usage": snap.Spent, "limit": snap.Limit, "usage_unit": r.Profile.unit(), "usage_unknown": snap.Tainted})
			return false
		}
		files, _ := gitOutput(c.Repo, "diff", "--name-only", "--diff-filter=U")
		files = strings.TrimSpace(strings.ReplaceAll(files, "\r\n", "\n"))
		if files == "" { // the rebase stopped for something other than a conflict
			return false
		}
		list := strings.Split(files, "\n")
		allowed := map[string]bool{}
		for _, f := range list {
			allowed[f] = true
		}
		before, err := worktreeSnapshot(c)
		if err != nil {
			r.Event(map[string]any{"event": "publish-error", "err": "cannot read worktree before resolving conflicts: " + err.Error()})
			return false
		}
		stopped, _ := git(r, "log", "-1", "--format=%h %s", "REBASE_HEAD")
		var res struct{ Status, Summary string }
		in := PromptInput{
			State:    Resolve,
			Preamble: fmt.Sprintf("Issue #%d\nCommit being applied: %s\nConflicted files:\n%s", c.Issue, stopped, files),
			Untrusted: map[string]string{
				"issue":    fmt.Sprintf("#%d: %s", c.Issue, c.Title),
				"comments": c.Comments,
			},
		}
		if agentPrompt(r, Resolve, in, &res) != Ok || res.Status != "resolved" {
			r.Event(map[string]any{"event": "publish-error", "err": "rebase conflict not resolved", "files": files, "summary": res.Summary})
			return false
		}
		after, err := worktreeSnapshot(c)
		if err != nil {
			r.Event(map[string]any{"event": "publish-error", "err": "cannot read worktree after resolving conflicts: " + err.Error()})
			return false
		}
		var outside []string
		for p, bst := range before {
			if allowed[p] {
				continue
			}
			if ast, ok := after[p]; !ok || ast != bst {
				outside = append(outside, p)
			}
		}
		for p := range after {
			if allowed[p] {
				continue
			}
			if _, ok := before[p]; !ok {
				outside = append(outside, p)
			}
		}
		if len(outside) > 0 {
			sort.Strings(outside)
			r.Event(map[string]any{"event": "publish-error", "err": "resolver edited files outside the conflicted files", "files": outside})
			return false
		}
		// grep exits 1 when no marker is left, which is the good case
		if left, _ := gitOutput(c.Repo, append([]string{"grep", "-l", "-E", conflictMarkerExpr, "--"}, list...)...); strings.TrimSpace(left) != "" {
			r.Event(map[string]any{"event": "publish-error", "err": "conflict markers left", "files": left})
			return false
		}
		if _, ok := git(r, append([]string{"add", "--"}, list...)...); !ok {
			return false
		}
		r.Event(map[string]any{"event": "conflict-resolved", "files": files, "summary": res.Summary})
		if _, ok := git(r, "-c", "core.editor=true", "rebase", "--continue"); ok {
			return true
		}
	}
	return false
}

// followUpReason says why a run needs a follow-up issue, or "" when it needs none.
func followUpReason(r *Run, exit Exit) string {
	switch {
	case exit == SplitExit:
		return "work does not fit one PR"
	case exit == GaveUp && r.Rounds >= maxExecute:
		return fmt.Sprintf("%d execute rounds without a PASS", r.Rounds)
	case exit == Ready && r.Ctx.Partial: // the PR closes the issue, so the rest needs its own
		return "the PR delivers part of the work"
	}
	return ""
}

// followUpBody is the done and remaining work for a follow-up, shortened by a Haiku session.
// The raw notes stand in when that session fails, so a follow-up is never lost to it.
func followUpBody(r *Run, reason string) string {
	c := r.Ctx
	raw := fmt.Sprintf("## Done so far\n%s\n\n## Remaining work\n%s", c.Summary, c.Feedback+c.Evidence)
	snap := r.Budget.Snapshot()
	if snap.Exhausted() {
		r.Event(map[string]any{"event": "run-budget-reached", "before": "summarize",
			"usage": snap.Spent, "limit": snap.Limit, "usage_unit": r.Profile.unit(), "usage_unknown": snap.Tainted})
		return tail(raw, 60000)
	}
	var res struct{ Body string }
	in := PromptInput{
		State:    Summarize,
		Preamble: fmt.Sprintf("Issue #%d\nReason for the follow-up: %s", c.Issue, reason),
		Untrusted: map[string]string{
			"issue":    fmt.Sprintf("#%d: %s", c.Issue, c.Title),
			"summary":  c.Summary,
			"feedback": c.Feedback,
			"evidence": c.Evidence,
		},
	}
	if agentPrompt(r, Summarize, in, &res) != Ok || strings.TrimSpace(res.Body) == "" {
		return tail(raw, 60000)
	}
	return res.Body
}

// followUp files the follow-up issue after 3 REVISE rounds or a partial delivery, and comments a split's breakdown on the issue.
// It needs a publish level; SM_EPIC, when set, is named in the follow-up.
func followUp(r *Run, exit Exit) {
	c := r.Ctx
	reason := followUpReason(r, exit)
	if r.Profile.Management.Mode == "service" {
		if c.Proposal != nil || reason != "" {
			if err := pendingFollowUp(r, exit); err != nil {
				c.ManagementError = "cannot persist issue proposal: " + err.Error()
				r.Event(map[string]any{"event": "issue-proposal-error", "err": err.Error()})
			}
		}
		return
	}
	if c.Level == levelNone || reason == "" {
		return
	}
	work := followUpBody(r, reason)
	if exit == SplitExit { // no PR, so the issue stays open: a copy of it would only split the same way again
		gh(r, "issue", "comment", strconv.Itoa(c.Issue), "--body", fmt.Sprintf(
			"agent-sm stopped: %s. Split this issue into sub-issues; agent-sm runs them in its place.\n\n%s", reason, work))
		r.Event(map[string]any{"event": "split-comment", "issue": c.Issue})
		return
	}
	body := fmt.Sprintf("%s\n\nReason for split: %s\n\nParent: #%d\nDependencies: #%d", work, reason, c.Issue, c.Issue)
	if epic := os.Getenv("SM_EPIC"); epic != "" {
		body += "\nEpic: #" + epic
	}
	if c.PR != "" {
		body += fmt.Sprintf("\nCreated by: PR #%s, which delivers part of #%d", c.PR, c.Issue)
	}
	if dup := duplicateIssue(r, "follow-up", c.Title, work); dup != "" { // add to it, not a copy of it
		num := dup[strings.LastIndex(dup, "/")+1:]
		gh(r, "issue", "comment", num, "--body", fmt.Sprintf("agent-sm found more of this work while running #%d (%s):\n\n%s", c.Issue, reason, work))
		r.Event(map[string]any{"event": "follow-up-duplicate", "url": dup})
		_ = r.UpdateRecord(func(rec *RunRecord) { rec.FollowUps = append(rec.FollowUps, dup) })
		if c.PR != "" {
			gh(r, "pr", "comment", c.PR, "--body", fmt.Sprintf("This PR delivers part of #%d. The remaining work is tracked in #%s.", c.Issue, num))
		}
		return
	}
	url, ok := gh(r, "issue", "create", "--title", c.Title, "--body", body, "--label", "follow-up")
	if !ok { // most likely the repo has no "follow-up" label yet: create it and retry once
		if _, made := gh(r, "label", "create", "follow-up", "--description", "Remaining work from an agent-sm run"); made {
			url, ok = gh(r, "issue", "create", "--title", c.Title, "--body", body, "--label", "follow-up")
		}
	}
	if !ok { // keep the remaining work on the issue, or it is lost
		gh(r, "issue", "comment", strconv.Itoa(c.Issue), "--body", fmt.Sprintf(
			"agent-sm ended (%s: %s) and could not file a follow-up issue.\n\n%s", exit, reason, work))
		return
	}
	r.Event(map[string]any{"event": "follow-up", "url": url})
	_ = r.UpdateRecord(func(rec *RunRecord) { rec.FollowUps = append(rec.FollowUps, url) })
	num := url[strings.LastIndex(url, "/")+1:]
	// a real sub-issue of the issue it came from, so that issue's sub-issue list shows what is left
	if id, ok := gh(r, "api", "repos/{owner}/{repo}/issues/"+num, "--jq", ".id"); ok {
		gh(r, "api", "-X", "POST", fmt.Sprintf("repos/{owner}/{repo}/issues/%d/sub_issues", c.Issue), "-F", "sub_issue_id="+id)
	}
	if c.PR != "" {
		gh(r, "pr", "comment", c.PR, "--body", fmt.Sprintf("This PR delivers part of #%d. The remaining work is in #%s, a new sub-issue of #%d.", c.Issue, num, c.Issue))
	}
}

// Diagnosis is what the auditor found in a failed run's logs, kept as diagnosis.json in its
// scratch directory; the board shows it and can file it as an issue (Issue holds that URL).
type Diagnosis struct {
	Exit  string `json:"exit"`
	Cause string `json:"cause"`
	Fix   string `json:"fix"`
	Kind  string `json:"kind"` // "bug" or "follow-up"
	Title string `json:"title"`
	Body  string `json:"body"`
	Issue string `json:"issue,omitempty"`
}

var diagnosing sync.Map // run directories with an audit going, so a double click starts one

// diagnoseRun runs the auditor on the finished run in dir (the page's Diagnose button) and
// writes diagnosis.json there. It never runs on its own: the audit is a paid session.
// The audit runs in a child `agent-sm diagnose` with profile, as runs do, so it uses the run's
// agent without touching the server's own settings that other requests read.
func diagnoseRun(ctx context.Context, dir, repo, exit string, profile Profile) (*Diagnosis, error) {
	if _, busy := diagnosing.LoadOrStore(dir, true); busy {
		return nil, fmt.Errorf("a diagnosis of this run is already going")
	}
	defer diagnosing.Delete(dir)
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(profile)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, self, "diagnose", dir, repo, exit)
	for _, e := range os.Environ() { // the audit must not write into the run's own events
		if k, _, _ := strings.Cut(e, "="); k != "SM_RESOLVED_CONFIG" && k != "SM_EVENTS" && k != "SM_SCRATCH" {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "SM_RESOLVED_CONFIG="+string(b))
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("the auditor failed: %s", auditFailure(string(out)))
	}
	var d Diagnosis
	b, err = os.ReadFile(filepath.Join(dir, "diagnosis.json"))
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	return &d, err
}

// auditFailure is why the `agent-sm diagnose` child failed: its last line, plus the reason the
// last agent-error or invalid-result event gave, which the session's stats line would hide.
func auditFailure(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	msg := lines[len(lines)-1]
	for i := len(lines) - 1; i >= 0; i-- {
		var e struct{ Event, Err, Stderr string }
		if json.Unmarshal([]byte(lines[i]), &e) != nil || (e.Event != "agent-error" && e.Event != "invalid-result") {
			continue
		}
		if e.Err == "" {
			e.Err = e.Stderr
		}
		msg += ": " + e.Err
		break
	}
	return tail(msg, 600)
}

// runProvider is the agent a run used, from the provider its events record; "" when none does.
func runProvider(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	provider := ""
	for _, line := range strings.Split(string(b), "\n") {
		var e struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal([]byte(line), &e) == nil && e.Provider != "" {
			provider = e.Provider
		}
	}
	return provider
}

// auditRun is the `agent-sm diagnose` child: one auditor session with the profile it was given.
func auditRun(ctx context.Context, dir, repo, exit string, profile Profile, sb SandboxConfig) (*Diagnosis, error) {
	c := &Ctx{}
	if b, err := os.ReadFile(filepath.Join(dir, "ctx.json")); err == nil {
		json.Unmarshal(b, c)
	}
	if fi, err := os.Stat(c.Repo); err != nil || !fi.IsDir() { // the run's worktree may be gone
		c.Repo = repo
	}
	c.Scratch = dir
	c.RunBudget, c.Cost, c.CostUnknown = 0, 0, 0 // the run's spent budget must not stop its audit; SessionLimit still applies
	issue := max(c.Issue, 1)
	id := RunID{Repo: canonicalMainRepo(c.Repo), Issue: issue, Attempt: 0}
	var rec *RunRecord
	if loaded, err := LoadRunRecord(dir); err == nil {
		rec = loaded
		if parsed, perr := ParseRunID(loaded.RunID); perr == nil {
			id = parsed
		}
	}
	r, err := NewRun(id, profile, ctx, RunOptions{
		Ctx:        c,
		Record:     rec,
		Budget:     NewBudget(0, profile.SessionLimit),
		Sandbox:    sb,
		ScratchDir: dir,
	})
	if err != nil {
		return nil, err
	}
	if _, err := ensurePromptManifest(r); err != nil {
		return nil, err
	}
	events, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	seenDir, seenRepo := dir, c.Repo // the paths as the auditor's sandbox shows them
	if sb.Mode == "podman" && !sb.Off {
		// podman mounts the scratch directory (the diagnose step's prompt files) at /sm and the repo at /work
		seenDir, seenRepo = "/sm (host path "+dir+")", "/work (host path "+c.Repo+")"
	}
	in := PromptInput{
		State:    Diagnose,
		Preamble: fmt.Sprintf("Issue #%d\nExit: %s\nScratch directory: %s (run.log, events.jsonl, ctx.json, transcripts/)\nRepository: %s", c.Issue, exit, seenDir, seenRepo),
		Untrusted: map[string]string{
			"issue":    fmt.Sprintf("#%d: %s", c.Issue, c.Title),
			"feedback": tail(c.Feedback, 4000),
			"verdict":  tail(c.Verdict, 2000),
			"logs":     tail(string(events), 20000),
		},
	}
	var d Diagnosis
	if o := agentPrompt(r, Diagnose, in, &d); o != Ok {
		return nil, fmt.Errorf("the auditor session ended %s", o)
	}
	d.Exit = exit
	return &d, writeJSONAtomic(filepath.Join(dir, "diagnosis.json"), d, true)
}

func validateDiagnosis(d Diagnosis) error {
	if !validDiagnosis(d) {
		return fmt.Errorf("invalid kind, title, cause, fix, or body length")
	}
	if strings.TrimSpace(d.Body) == "" {
		return fmt.Errorf("body must be non-empty and at most %d bytes", maxDiagnosisBodyBytes)
	}
	return nil
}

var fileDiagnosisMu sync.Mutex // one filing at a time, so a double click files one issue

// fileDiagnosis creates the issue a diagnosis proposes and records its URL in diagnosis.json.
// A diagnosis already filed returns its issue again.
func fileDiagnosis(ctx context.Context, p Profile, dir, repo string, issue int) (string, error) {
	fileDiagnosisMu.Lock()
	defer fileDiagnosisMu.Unlock()
	path := filepath.Join(dir, "diagnosis.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("this run has no diagnosis")
	}
	var d Diagnosis
	if err := json.Unmarshal(b, &d); err != nil {
		return "", fmt.Errorf("diagnosis.json is invalid: %w", err)
	}
	if err := validateDiagnosis(d); err != nil {
		return "", fmt.Errorf("diagnosis.json is invalid: %w", err)
	}
	if d.Issue != "" {
		return d.Issue, nil
	}
	body := fmt.Sprintf("%s\n\nFound by the agent-sm auditor in the failed run of #%d (exit: %s).", d.Body, issue, d.Exit)
	if events, _ := os.ReadFile(filepath.Join(dir, "events.jsonl")); d.Kind == "bug" && strings.Contains(string(events), baseFails+`"`) {
		body += "\n\n" + fixesBaseMarker
	}
	dupRun := &Run{Profile: p, Root: ctx, Ctx: &Ctx{Repo: repo, Issue: issue}}
	if dup := duplicateIssue(dupRun, d.Kind, d.Title, d.Body); dup != "" { // the board links the issue that already has it
		if out, err := shWithProfile(p, ctx, repo, "gh", "issue", "comment", dup, "--body", body); err != nil {
			return "", fmt.Errorf("gh issue comment: %s", tail(out, 300))
		}
		d.Issue = dup
		return d.Issue, writeJSONAtomic(path, d, true)
	}
	args := []string{"issue", "create", "--title", d.Title, "--body", body}
	out, err := shWithProfile(p, ctx, repo, "gh", append(args, "--label", d.Kind)...)
	if err != nil { // the repo may have no such label
		out, err = shWithProfile(p, ctx, repo, "gh", args...)
	}
	if err != nil {
		return "", fmt.Errorf("gh issue create: %s", tail(out, 300))
	}
	d.Issue = strings.TrimSpace(out)
	if d.Kind == "follow-up" { // a sub-issue of the run's issue, as followUp files them
		num := d.Issue[strings.LastIndex(d.Issue, "/")+1:]
		if id, err := shWithProfile(p, ctx, repo, "gh", "api", "repos/{owner}/{repo}/issues/"+num, "--jq", ".id"); err == nil {
			shWithProfile(p, ctx, repo, "gh", "api", "-X", "POST", fmt.Sprintf("repos/{owner}/{repo}/issues/%d/sub_issues", issue), "-F", "sub_issue_id="+strings.TrimSpace(id))
		}
	}
	return d.Issue, writeJSONAtomic(path, d, true)
}

// fixesBaseMarker in an issue body skips the base check in prepare: that issue is the fix.
// A bug filed from the diagnosis of a run that stopped on its base gets it, so that bug can run.
const fixesBaseMarker = "agent-sm: fixes-base"

// baseFails ends the prepare error of a base whose checks fail before any change.
const baseFails = " fails its checks before any change"

// stopGhidra ends any bridge on the run's project copy (the old end-of-epic check).
func stopGhidra(r *Run) {
	if r != nil && r.Profile.Legacy && r.Ctx.Ghidra != "" && r.Ctx.Ghidra != "none" {
		r.Sh(r.Ctx.Repo, "ghidra", "--project", r.Ctx.Ghidra, "--program", "arm9.bin", "stop")
	}
}
