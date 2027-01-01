package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	sepRe         = regexp.MustCompile(`&&|\|\||;|\||\n`)
	wordRe        = regexp.MustCompile(`^[a-z./~][\w./~+-]*( [\w-]+)?$`) // a command starts lowercase, so hex addresses and prose do not count
	heredocRe     = regexp.MustCompile(`<<-?\s*['"]?(\w+)['"]?`)
	quotedRe      = regexp.MustCompile(`'[^']*'|"[^"]*"`)
	shKeyword     = map[string]bool{"for": true, "do": true, "done": true, "if": true, "then": true, "fi": true, "else": true, "while": true, "case": true, "esac": true}
	twoWord       = map[string]bool{"git": true, "gh": true, "cargo": true, "rtk": true, "ghidra": true, "dotnet": true, "go": true}
	issueBranchRe = regexp.MustCompile(`^sm/issue-([1-9][0-9]*)(?:-[1-9][0-9]*)?$`)
)

// handledElsewhere says why this run has nothing left to do: the issue is closed, or another
// attempt's PR for it is open. "" means go on. A gh error fails open: the guard only saves work.
// A merged PR alone does not stop the run: a partial fix ("Refs #N") leaves the issue open on purpose.
func handledElsewhere(r *Run) string {
	c := r.Ctx
	ref := c.EffectiveIssueRef()
	if ref.Provider != "github" {
		return ""
	}
	n := strconv.Itoa(c.Issue)
	if num, ok := ref.GitHubNumber(); ok {
		n = strconv.Itoa(num)
	}
	if out, err := r.Sh(c.Repo, "gh", "issue", "view", n, "--json", "state", "--jq", ".state"); err == nil && strings.TrimSpace(out) == "CLOSED" {
		return "issue #" + n + " is closed"
	}
	// shortcut: scans the 100 newest open PRs only; fine while attempts of one issue are recent.
	out, err := r.Sh(c.Repo, "gh", "pr", "list", "--state", "open", "--limit", "100", "--json", "headRefName,url")
	var prs []struct{ HeadRefName, URL string }
	if err != nil || json.Unmarshal([]byte(out), &prs) != nil {
		r.Event(map[string]any{"event": "handled-check", "err": "gh pr list failed", "out": tail(out, 300)})
		return ""
	}
	for _, p := range prs {
		if m := issueBranchRe.FindStringSubmatch(p.HeadRefName); m != nil && m[1] == n && p.HeadRefName != c.Branch {
			return "another attempt's PR is open: " + p.URL
		}
	}
	return ""
}

// prRef is the open PR an issue's sm branch (sm/issue-N or sm/issue-N-K) was pushed for.
type prRef struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// issuePRs maps each issue with an open sm PR to that PR. A gh error gives no PRs, so the list still shows.
// shortcut: scans the 100 newest open PRs only, as handledElsewhere does; an older PR shows no tag.
func issuePRs(ctx context.Context, prof Profile, repo string) map[int]prRef {
	prs := map[int]prRef{}
	out, err := shWithProfile(prof, ctx, repo, "gh", "pr", "list", "--state", "open", "--limit", "100", "--json", "number,headRefName,url")
	var list []struct {
		Number      int
		HeadRefName string
		URL         string
	}
	if err != nil || json.Unmarshal([]byte(out), &list) != nil {
		return prs
	}
	for _, p := range list {
		if m := issueBranchRe.FindStringSubmatch(p.HeadRefName); m != nil {
			if n, _ := strconv.Atoi(m[1]); prs[n].URL == "" {
				prs[n] = prRef{p.Number, p.URL}
			}
		}
	}
	return prs
}

func issueBranchName(issue, attempt int) string {
	name := "sm/issue-" + strconv.Itoa(issue)
	if attempt > 0 {
		name += "-" + strconv.Itoa(attempt)
	}
	return name
}

func issueRefBranchName(ref IssueRef, attempt int) string {
	if n, ok := ref.GitHubNumber(); ok {
		return issueBranchName(n, attempt)
	}
	name := "sm/issue-" + ref.BranchSlug()
	if attempt > 0 {
		name += "-attempt-" + strconv.Itoa(attempt)
	}
	return name
}

// An empty worktreeRoot selects only a branch, for direct CLI runs.
func nextIssueBranch(ctx context.Context, p Profile, repo string, issue int, worktreeRoot string) (string, string, error) {
	return nextIssueRefBranch(ctx, p, repo, GitHubIssueRef(issue), worktreeRoot)
}

func nextIssueRefBranch(ctx context.Context, p Profile, repo string, ref IssueRef, worktreeRoot string) (string, string, error) {
	if err := ref.Validate(); err != nil {
		return "", "", err
	}
	registered := map[string]bool{}
	if worktreeRoot != "" {
		out, err := shWithProfile(p, ctx, repo, "git", "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return "", "", fmt.Errorf("list worktrees: %w: %s", err, tail(out, 300))
		}
		for _, field := range strings.Split(out, "\x00") {
			if path, ok := strings.CutPrefix(field, "worktree "); ok {
				registered[filepath.Clean(path)] = true
			}
		}
	}
	baseBranch := issueRefBranchName(ref, 0)
	wtPrefix := ref.ScratchSegment() + "-sm"
	localRefs := map[string]bool{}
	out, err := shWithProfile(p, ctx, repo, "git", "for-each-ref", "--format=%(refname)", "refs/heads/"+baseBranch, "refs/heads/"+baseBranch+"/*", "refs/heads/"+baseBranch+"-*")
	if err != nil {
		return "", "", fmt.Errorf("check local branches for %s: %w: %s", baseBranch, err, tail(out, 300))
	}
	for _, rname := range strings.Fields(out) {
		localRefs[rname] = true
	}
	remoteRefs := map[string]bool{}
	out, err = shWithProfile(p, ctx, repo, "git", "ls-remote", "--heads", "origin", "refs/heads/"+baseBranch, "refs/heads/"+baseBranch+"/*", "refs/heads/"+baseBranch+"-*")
	if err != nil {
		return "", "", fmt.Errorf("check remote branches for %s: %w: %s", baseBranch, err, tail(out, 300))
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			remoteRefs[fields[1]] = true
		}
	}
	refTaken := func(refs map[string]bool, branch string) bool {
		target := "refs/heads/" + branch
		if refs[target] {
			return true
		}
		prefix := target + "/"
		for rname := range refs {
			if strings.HasPrefix(rname, prefix) {
				return true
			}
		}
		return false
	}
	for attempt := 0; ; attempt++ {
		branch := issueRefBranchName(ref, attempt)
		dir := ""
		if worktreeRoot != "" {
			suffix := strings.TrimPrefix(branch, baseBranch)
			dir = filepath.Join(worktreeRoot, wtPrefix+suffix)
			if registered[dir] {
				continue
			}
			if _, err := os.Lstat(dir); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				return "", "", fmt.Errorf("check worktree %s: %w", dir, err)
			}
		}
		if refTaken(localRefs, branch) || refTaken(remoteRefs, branch) {
			continue
		}
		out, err = shWithProfile(p, ctx, repo, "gh", "pr", "list", "--head", branch, "--state", "all", "--limit", "1", "--json", "number")
		if err != nil {
			return "", "", fmt.Errorf("check PRs for %s: %w: %s", branch, err, tail(out, 300))
		}
		var prs []struct {
			Number int `json:"number"`
		}
		if err := json.Unmarshal([]byte(out), &prs); err != nil || prs == nil {
			return "", "", fmt.Errorf("invalid PR lookup response for %s", branch)
		}
		for _, pr := range prs {
			if pr.Number <= 0 {
				return "", "", fmt.Errorf("invalid PR identity for %s", branch)
			}
		}
		if len(prs) == 0 {
			return branch, dir, nil
		}
	}
}

func checkRunBranch(r *Run) error {
	c := r.Ctx
	ref := c.EffectiveIssueRef()
	if c.IsRevision {
		if strings.TrimSpace(c.Branch) == "" {
			return fmt.Errorf("missing revision branch for issue %d", c.Issue)
		}
	} else if ref.Provider == "github" || ref.IsZero() {
		match := issueBranchRe.FindStringSubmatch(c.Branch)
		if match == nil || match[1] != strconv.Itoa(c.Issue) {
			return fmt.Errorf("invalid run branch %q for issue %d", c.Branch, c.Issue)
		}
	} else {
		base := issueRefBranchName(ref, 0)
		_, ok := issueBranchAttempt(c.Branch)
		if !ok || (c.Branch != base && !strings.HasPrefix(c.Branch, base+"-attempt-")) {
			return fmt.Errorf("invalid run branch %q for issue %s", c.Branch, ref.String())
		}
	}
	out, err := r.Sh(c.Repo, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return fmt.Errorf("read run branch: %w: %s", err, tail(out, 300))
	}
	if strings.TrimSpace(out) != c.Branch {
		return fmt.Errorf("run branch changed: expected %s, got %s", c.Branch, strings.TrimSpace(out))
	}
	return nil
}

// stripHeredocs drops each heredoc body: the lines after a "<<WORD" marker up to the line holding WORD.
func stripHeredocs(cmd string) string {
	for {
		m := heredocRe.FindStringSubmatchIndex(cmd)
		if m == nil {
			return cmd
		}
		word := cmd[m[2]:m[3]]
		nl := strings.Index(cmd[m[1]:], "\n")
		if nl < 0 { // marker on the last line: no body
			return cmd[:m[0]] + cmd[m[1]:]
		}
		bodyStart := m[1] + nl + 1
		end := len(cmd)
		pos := bodyStart
		for _, line := range strings.SplitAfter(cmd[bodyStart:], "\n") {
			pos += len(line)
			if strings.TrimSpace(line) == word {
				end = pos
				break
			}
		}
		cmd = cmd[:m[0]] + cmd[m[1]:bodyStart] + cmd[end:]
	}
}

// cmdWords reduces a shell line to the command words it runs: "git log" for git/gh/cargo/rtk/ghidra
// (their subcommand matters for allow lists), the first word for anything else.
func cmdWords(cmd string) []string {
	var out []string
	cmd = quotedRe.ReplaceAllString(stripHeredocs(cmd), `""`) // heredoc bodies and quoted text are arguments, not commands
	for _, seg := range sepRe.Split(cmd, -1) {
		f := strings.Fields(seg)
		for len(f) > 0 && strings.Contains(f[0], "=") && !strings.HasPrefix(f[0], "-") {
			f = f[1:] // VAR=value prefix
		}
		for len(f) > 0 && (f[0] == "do" || f[0] == "then" || f[0] == "else") {
			f = f[1:] // keyword that precedes a command
		}
		if len(f) == 0 || shKeyword[f[0]] {
			continue
		}
		w := f[0]
		if twoWord[w] && len(f) > 1 && !strings.HasPrefix(f[1], "-") {
			w += " " + f[1]
		}
		if wordRe.MatchString(w) {
			out = append(out, w)
		}
	}
	return out
}

// Commands an audited agent may never run: they change git history, GitHub, or delete trees.
// Matching is by command prefix, so this is a best-effort guard, not a sandbox: run audits in a
// throwaway clone with no push access.
var outward = []string{"git push", "git commit", "git checkout", "git switch", "git reset", "git rebase",
	"git branch", "git merge", "git stash", "gh pr", "gh issue edit", "gh issue create", "gh issue comment",
	"gh issue close", "gh issue reopen", "gh api", "rm -rf", "rm -r", "sudo"}

var auditDeny = func() string {
	var l []string
	for _, o := range outward {
		l = append(l, "Bash("+o+":*)", "Bash(rtk "+o+":*)", "Bash(rtk proxy "+o+":*)")
	}
	return strings.Join(l, ",")
}()

// neverSuggest: a command key that must not be proposed for an allow list.
func neverSuggest(key string) bool {
	k := strings.TrimPrefix(strings.TrimPrefix(key, "rtk "), "proxy ")
	if k == "rm" || k == "sudo" || k == "rtk" {
		return true
	}
	for _, o := range outward {
		if k == o || strings.HasPrefix(k, o+" ") {
			return true
		}
	}
	return false
}

// withRTK adds, for every Bash(cmd:*) entry, the forms the RTK rule makes agents type:
// "rtk cmd" and "rtk proxy cmd". Never a bare Bash(rtk:*): rtk can run any command.
func withRTK(allow string) string {
	out := allow
	for _, a := range strings.Split(allow, ",") {
		if cmd, ok := strings.CutPrefix(strings.TrimSpace(a), "Bash("); ok && !strings.HasPrefix(cmd, "rtk ") {
			out += ",Bash(rtk " + cmd + ",Bash(rtk proxy " + cmd
		}
	}
	return out
}

// baseBranch is the branch runs start from and publish rebases onto (SM_BASE, default origin/main).
func baseBranch(p Profile) string {
	return p.Base
}

// suggestAllow builds an allow list from what a state really used, plus a small floor.
func suggestAllow(state string, called, bash map[string]int) string {
	set := map[string]bool{"Read": true, "Grep": true, "Glob": true}
	if state == "execute" {
		set["Edit"], set["Write"] = true, true
	}
	for t := range called {
		switch t {
		case "StructuredOutput", "Bash":
		case "Edit", "Write", "NotebookEdit":
			if state == "execute" {
				set[t] = true
			}
		default:
			set[t] = true
		}
	}
	for k := range bash {
		if !neverSuggest(k) {
			set["Bash("+k+":*)"] = true
		}
	}
	var l []string
	for t := range set {
		l = append(l, t)
	}
	sort.Strings(l)
	return strings.Join(l, ",")
}

var (
	depHeadRe = regexp.MustCompile(`(?im)^#{1,6}\s*(depends on|dependencies)\b.*$`)
	depListRe = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+`)
	depLineRe = regexp.MustCompile(`^(?:depends on|blocked by)\b`)
	headRe    = regexp.MustCompile(`(?m)^#{1,6}\s`)
	issueRe   = regexp.MustCompile(`#(\d+)`)
)

// dependencies reads list entries under "Dependencies" and explicit "depends on"/"blocked by"
// lines under either dependency heading. Parent, Epic, Related and contextual prose are ignored.
func dependencies(body string) []int {
	loc := depHeadRe.FindStringIndex(body)
	if loc == nil {
		return nil
	}
	head := strings.ToLower(body[loc[0]:loc[1]])
	rest := body[loc[1]:]
	if m := headRe.FindStringIndex(rest); m != nil {
		rest = rest[:m[0]]
	}
	var deps []int
	for _, line := range strings.Split(rest, "\n") {
		l := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(line, "**", "")))
		if strings.Contains(l, "parent") || strings.Contains(l, "epic") || strings.Contains(l, "related") {
			continue
		}
		list := depListRe.FindStringIndex(l)
		if list != nil {
			l = l[list[1]:]
		}
		onlyDeps := strings.Contains(head, "dependencies")
		if !(onlyDeps && list != nil) && !depLineRe.MatchString(l) {
			continue
		}
		for _, m := range issueRe.FindAllStringSubmatch(line, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil {
				deps = append(deps, n)
			}
		}
	}
	return deps
}

// cleanupWorktree removes the run's worktree and its merged local branch after a merge.
// The run lives inside the worktree, so the main checkout is found through the common git dir.
func cleanupWorktree(r *Run) {
	c := r.Ctx
	if !c.Merged {
		return
	}
	if err := checkRunBranch(r); err != nil {
		r.Event(map[string]any{"event": "cleanup-error", "err": err.Error()})
		return
	}
	common, err := r.Sh(c.Repo, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	repo, _ := filepath.Abs(c.Repo)
	main := filepath.Dir(strings.TrimSpace(common))
	if err != nil || main == repo {
		r.Event(map[string]any{"event": "cleanup-skipped", "why": "not a linked worktree"})
		return
	}
	if out, err := r.Sh(main, "git", "worktree", "remove", repo); err != nil {
		r.Event(map[string]any{"event": "cleanup-error", "out": tail(out, 300)})
		return
	}
	if out, err := r.Sh(main, "git", "branch", "-D", "--", c.Branch); err != nil {
		r.Event(map[string]any{"event": "cleanup-error", "out": tail(out, 300)})
		return
	}
	r.Event(map[string]any{"event": "worktree-removed", "path": repo})
}
