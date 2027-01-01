package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LocateRunQuery identifies an existing run to revise by RunID or (Repo, Issue) plus optional PR/Branch filters.
type LocateRunQuery struct {
	ScratchRoot string
	RunID       string
	Repo        string
	Issue       int
	PR          string
	Branch      string
}

// LocatedRun holds the resolved RunID, scratch directory, RunRecord, and Ctx for an existing run.
type LocatedRun struct {
	ID         RunID
	ScratchDir string
	Record     *RunRecord
	Ctx        *Ctx
}

// RevisionSpec configures a human-initiated revision on an existing worktree, branch, or draft PR.
type RevisionSpec struct {
	Worktree         string
	PR               string
	Note             string
	NoteSource       string
	AllowScopeChange bool
	Level            string
	ScratchRoot      string
	Sandbox          *SandboxConfig
}

func newAnnotationID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "ann-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("ann-%d", time.Now().UnixNano())
}

// formatHumanNotes renders all append-only human directives from RunRecord for agent prompts.
func formatHumanNotes(r *Run) string {
	if r == nil {
		return ""
	}
	r.recordMu.RLock()
	defer r.recordMu.RUnlock()
	if r.Record == nil || len(r.Record.HumanAnnotations) == 0 {
		return ""
	}
	var b strings.Builder
	for i, ann := range r.Record.HumanAnnotations {
		if i > 0 {
			b.WriteString("\n\n")
		}
		meta := ann.CreatedAt
		if ann.Source != "" {
			meta += " (" + ann.Source + ")"
		}
		fmt.Fprintf(&b, "[%d] %s: %s", i+1, meta, strings.TrimSpace(ann.Text))
	}
	return b.String()
}

// locateRun finds an existing run by RunID or by (Repo, Issue) with optional PR/Branch filters.
func locateRun(q LocateRunQuery) (*LocatedRun, error) {
	root := q.ScratchRoot
	if root == "" {
		root = scratchRoot()
	}
	if strings.TrimSpace(q.RunID) != "" {
		id, dir, err := resolveRunID(root, strings.TrimSpace(q.RunID))
		if err != nil {
			return nil, fmt.Errorf("locate run %q: %w", q.RunID, err)
		}
		return loadLocatedRun(id, dir, q)
	}
	if q.Issue <= 0 {
		return nil, fmt.Errorf("locate run: positive issue number or --run is required")
	}
	mainRepo := canonicalMainRepo(q.Repo)
	if mainRepo == "" && q.Repo != "" {
		mainRepo = filepath.Clean(q.Repo)
	}
	dirs := runDirs(root)
	type candidate struct {
		id    RunID
		dir   string
		mtime int64
		loc   *LocatedRun
	}
	var matches []candidate
	for id, dir := range dirs {
		if id.Issue != q.Issue {
			continue
		}
		if mainRepo != "" && filepath.Clean(id.Repo) != filepath.Clean(mainRepo) {
			continue
		}
		loc, err := loadLocatedRun(id, dir, q)
		if err != nil {
			continue
		}
		if q.PR != "" && loc.Record.PR != q.PR {
			continue
		}
		if q.Branch != "" && loc.Record.Branch != q.Branch {
			continue
		}
		matches = append(matches, candidate{id: id, dir: dir, mtime: runDirMtime(dir), loc: loc})
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no matching run for repo=%s issue=%d: %w", mainRepo, q.Issue, fs.ErrNotExist)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].mtime != matches[j].mtime {
			return matches[i].mtime > matches[j].mtime
		}
		return matches[i].id.Attempt > matches[j].id.Attempt
	})
	return matches[0].loc, nil
}

func loadLocatedRun(id RunID, dir string, q LocateRunQuery) (*LocatedRun, error) {
	rec, err := LoadRunRecord(dir)
	if err != nil {
		return nil, err
	}
	if q.Issue > 0 && rec.Issue != q.Issue {
		return nil, fmt.Errorf("run %s is for issue #%d, not #%d", id.String(), rec.Issue, q.Issue)
	}
	if q.Repo != "" {
		wantRepo := canonicalMainRepo(q.Repo)
		if wantRepo != "" && filepath.Clean(rec.Repo) != filepath.Clean(wantRepo) {
			return nil, fmt.Errorf("run %s is for repo %s, not %s", id.String(), rec.Repo, wantRepo)
		}
	}
	c := &Ctx{
		Repo:   rec.Repo,
		Issue:  rec.Issue,
		Branch: rec.Branch,
		Base:   rec.Base,
		PR:     rec.PR,
		Rounds: rec.Rounds,
	}
	if b, err := os.ReadFile(filepath.Join(dir, "ctx.json")); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if c.PR == "" && rec.PR != "" {
		c.PR = rec.PR
	}
	if c.Branch == "" && rec.Branch != "" {
		c.Branch = rec.Branch
	}
	if c.Base == "" && rec.Base != "" {
		c.Base = rec.Base
	}
	return &LocatedRun{
		ID:         id,
		ScratchDir: dir,
		Record:     rec,
		Ctx:        c,
	}, nil
}

func revisionBaseRef(r *Run) string {
	c := r.Ctx
	if c.BaseRefName != "" {
		ref := strings.TrimPrefix(c.BaseRefName, "origin/")
		if _, err := r.Sh(c.Repo, "git", "rev-parse", "--verify", "origin/"+ref); err == nil {
			return "origin/" + ref
		}
		if _, err := r.Sh(c.Repo, "git", "rev-parse", "--verify", ref); err == nil {
			return ref
		}
	}
	if c.Base != "" {
		return c.Base
	}
	return baseBranch(r.Profile)
}

func revisionMergeBase(r *Run) (string, error) {
	baseRef := revisionBaseRef(r)
	if baseRef == "" {
		return "", fmt.Errorf("missing base ref")
	}
	out, err := r.Sh(r.Ctx.Repo, "git", "merge-base", baseRef, "HEAD")
	if err != nil {
		return "", fmt.Errorf("git merge-base %s HEAD: %w: %s", baseRef, err, tail(out, 200))
	}
	mb := strings.TrimSpace(out)
	if mb == "" {
		return "", fmt.Errorf("empty merge-base for %s", baseRef)
	}
	return mb, nil
}

type ghPRView struct {
	Number      int    `json:"number"`
	URL         string `json:"url"`
	State       string `json:"state"`
	IsDraft     bool   `json:"isDraft"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	HeadRefOid  string `json:"headRefOid"`
}

func fetchPRMetadata(ctx context.Context, p Profile, repo, pr string) (*ghPRView, error) {
	out, err := shWithProfile(p, ctx, repo, "gh", "pr", "view", pr, "--json", "number,url,state,isDraft,baseRefName,headRefName,headRefOid")
	if err != nil {
		return nil, fmt.Errorf("gh pr view %s: %w: %s", pr, err, tail(out, 300))
	}
	var pv ghPRView
	if err := json.Unmarshal([]byte(out), &pv); err != nil {
		return nil, fmt.Errorf("parse gh pr view %s: %w", pr, err)
	}
	if pv.State != "" && pv.State != "OPEN" {
		return nil, fmt.Errorf("PR #%s is %s (must be OPEN to revise)", pr, pv.State)
	}
	return &pv, nil
}

func findWorktreeForBranch(ctx context.Context, p Profile, repo, branch string) (string, error) {
	if branch == "" {
		return "", nil
	}
	out, err := shWithProfile(p, ctx, repo, "git", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", fmt.Errorf("list worktrees: %w: %s", err, tail(out, 300))
	}
	wantRef := "refs/heads/" + branch
	var curPath, curBranch string
	flush := func() string {
		if curPath != "" && curBranch == wantRef {
			if _, err := os.Stat(curPath); err == nil {
				return curPath
			}
		}
		return ""
	}
	for _, field := range strings.Split(out, "\x00") {
		if field == "" {
			if match := flush(); match != "" {
				return match, nil
			}
			curPath, curBranch = "", ""
			continue
		}
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			curPath = filepath.Clean(path)
		} else if ref, ok := strings.CutPrefix(field, "branch "); ok {
			curBranch = ref
		}
	}
	if match := flush(); match != "" {
		return match, nil
	}
	return "", nil
}

func nextRevisionWorktreeDir(mainRepo string, issue int) (string, error) {
	wtRoot := filepath.Join(filepath.Dir(mainRepo), filepath.Base(mainRepo)+"-worktrees")
	for k := 1; ; k++ {
		dir := filepath.Join(wtRoot, fmt.Sprintf("%d-sm-rev-%d", issue, k))
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			return dir, nil
		} else if err != nil {
			return "", fmt.Errorf("check revision worktree %s: %w", dir, err)
		}
	}
}

func restoreCandidatePatch(ctx context.Context, p Profile, wtDir, scratchDir string, rec *RunRecord) error {
	if rec == nil {
		return nil
	}
	var treeErr error
	if rec.CandidateTree != "" {
		headTreeOut, err := shWithProfile(p, ctx, wtDir, "git", "rev-parse", "HEAD^{tree}")
		if err == nil && strings.TrimSpace(headTreeOut) == rec.CandidateTree {
			return nil
		}
		if statusOut, err := shWithProfile(p, ctx, wtDir, "git", "status", "--porcelain"); err == nil && strings.TrimSpace(statusOut) != "" {
			// Worktree already has local changes; check if write-tree matches candidate.
			if wtTree, err := shWithProfile(p, ctx, wtDir, "git", "write-tree"); err == nil && strings.TrimSpace(wtTree) == rec.CandidateTree {
				return nil
			}
		}
		// Prefer tree-exact restoration over git apply to avoid conflicts on multi-commit revision artifacts.
		if out, err := shWithProfile(p, ctx, wtDir, "git", "read-tree", rec.CandidateTree); err == nil {
			if out, err := shWithProfile(p, ctx, wtDir, "git", "checkout-index", "-a", "-f"); err != nil {
				return fmt.Errorf("checkout candidate tree %s: %w: %s", rec.CandidateTree, err, tail(out, 300))
			}
			return nil
		} else {
			treeErr = fmt.Errorf("restore candidate tree %s: %w: %s", rec.CandidateTree, err, tail(out, 300))
		}
	}
	if rec.DiffArtifact != "" && scratchDir != "" {
		if err := verifyDiffArtifact(scratchDir, rec.DiffArtifact, rec.DiffHash); err == nil {
			patchPath := filepath.Join(scratchDir, filepath.FromSlash(rec.DiffArtifact))
			if out, err := shWithProfile(p, ctx, wtDir, "git", "apply", "--index", patchPath); err == nil {
				return nil
			} else {
				return fmt.Errorf("apply recorded candidate patch: %w: %s", err, tail(out, 300))
			}
		}
	}
	if treeErr != nil {
		return treeErr
	}
	return nil
}

// prepareRevision validates or adopts an existing worktree, or cleanly creates a revision worktree
// from the recorded candidate patch or existing PR branch, appends the human annotation, and
// preserves historical vs per-invocation cost/budget accounting.
func prepareRevision(ctx context.Context, p Profile, loc *LocatedRun, spec RevisionSpec) (*Run, State, error) {
	note := strings.TrimSpace(spec.Note)
	if note == "" {
		return nil, 0, fmt.Errorf("revision note must not be empty")
	}
	if loc == nil || loc.Record == nil || loc.Ctx == nil {
		return nil, 0, fmt.Errorf("located run is required")
	}
	rec := loc.Record
	c := loc.Ctx
	mainRepo := canonicalMainRepo(rec.Repo)
	if mainRepo == "" {
		mainRepo = rec.Repo
	}

	prNum := strings.TrimSpace(spec.PR)
	if prNum == "" {
		prNum = rec.PR
	}
	var prView *ghPRView
	if prNum != "" {
		var err error
		prView, err = fetchPRMetadata(ctx, p, mainRepo, prNum)
		if err != nil {
			return nil, 0, err
		}
		if rec.Branch == "" {
			rec.Branch = prView.HeadRefName
		} else if prView.HeadRefName != "" && rec.Branch != prView.HeadRefName {
			return nil, 0, fmt.Errorf("PR #%s head branch %q does not match recorded branch %q", prNum, prView.HeadRefName, rec.Branch)
		}
		if rec.PRHead != "" && prView.HeadRefOid != "" && rec.PRHead != prView.HeadRefOid {
			return nil, 0, fmt.Errorf("remote PR #%s head diverged: recorded %s, remote %s", prNum, rec.PRHead, prView.HeadRefOid)
		}
		if rec.PRHead == "" && prView.HeadRefOid != "" {
			rec.PRHead = prView.HeadRefOid
		}
		rec.PR = strconv.Itoa(prView.Number)
		rec.BaseRefName = prView.BaseRefName
		c.PR = rec.PR
		c.BaseRefName = prView.BaseRefName
		if c.Base == "" && prView.BaseRefName != "" {
			c.Base = "origin/" + prView.BaseRefName
		}
	}

	branch := rec.Branch
	if branch == "" {
		branch = c.Branch
	}
	if branch == "" {
		return nil, 0, fmt.Errorf("cannot determine branch for revision (supply --worktree or --pr)")
	}

	wtDir := strings.TrimSpace(spec.Worktree)
	if wtDir != "" {
		abs, err := filepath.Abs(wtDir)
		if err != nil {
			return nil, 0, fmt.Errorf("resolve worktree %s: %w", wtDir, err)
		}
		wtDir = abs
		top, err := shWithProfile(p, ctx, wtDir, "git", "rev-parse", "--show-toplevel")
		if err != nil {
			return nil, 0, fmt.Errorf("invalid worktree %s: %w: %s", wtDir, err, tail(top, 200))
		}
		curBranchOut, err := shWithProfile(p, ctx, wtDir, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return nil, 0, fmt.Errorf("worktree %s is not on a branch: %w", wtDir, err)
		}
		curBranch := strings.TrimSpace(curBranchOut)
		if curBranch != branch {
			return nil, 0, fmt.Errorf("worktree %s is on branch %q, expected %q", wtDir, curBranch, branch)
		}
		if prView != nil && prView.HeadRefOid != "" {
			headOut, err := shWithProfile(p, ctx, wtDir, "git", "rev-parse", "HEAD")
			if err == nil && strings.TrimSpace(headOut) != prView.HeadRefOid {
				if _, ancErr := shWithProfile(p, ctx, wtDir, "git", "merge-base", "--is-ancestor", prView.HeadRefOid, "HEAD"); ancErr != nil {
					return nil, 0, fmt.Errorf("worktree HEAD %s is not based on PR #%s head %s", strings.TrimSpace(headOut), prNum, prView.HeadRefOid)
				}
			}
		}
	} else {
		existingWT, err := findWorktreeForBranch(ctx, p, mainRepo, branch)
		if err != nil {
			return nil, 0, err
		}
		if existingWT != "" {
			wtDir = existingWT
		} else {
			newWT, err := nextRevisionWorktreeDir(mainRepo, rec.Issue)
			if err != nil {
				return nil, 0, err
			}
			if prView != nil || rec.PRHead != "" {
				if out, err := shWithProfile(p, ctx, mainRepo, "git", "fetch", "--", "origin", branch); err != nil {
					return nil, 0, fmt.Errorf("fetch origin %s: %w: %s", branch, err, tail(out, 300))
				}
				baseRef := c.Base
				if baseRef == "" {
					baseRef = baseBranch(p)
				}
				var fetchBase string
				if strings.HasPrefix(baseRef, "origin/") {
					fetchBase = strings.TrimPrefix(baseRef, "origin/")
				} else if strings.HasPrefix(c.BaseRefName, "origin/") {
					fetchBase = strings.TrimPrefix(c.BaseRefName, "origin/")
				} else if prView != nil && prView.BaseRefName != "" {
					fetchBase = strings.TrimPrefix(prView.BaseRefName, "origin/")
				}
				if fetchBase != "" && fetchBase != branch {
					if out, err := shWithProfile(p, ctx, mainRepo, "git", "fetch", "--", "origin", fetchBase); err != nil {
						return nil, 0, fmt.Errorf("fetch origin %s: %w: %s", fetchBase, err, tail(out, 300))
					}
				}
				if rec.PRHead != "" {
					remoteHeadOut, err := shWithProfile(p, ctx, mainRepo, "git", "rev-parse", "refs/remotes/origin/"+branch)
					if err != nil {
						return nil, 0, fmt.Errorf("verify remote branch origin/%s: %w", branch, err)
					}
					if strings.TrimSpace(remoteHeadOut) != rec.PRHead {
						return nil, 0, fmt.Errorf("remote branch origin/%s diverged: recorded %s, remote %s", branch, rec.PRHead, strings.TrimSpace(remoteHeadOut))
					}
				}
				if out, err := shWithProfile(p, ctx, mainRepo, "git", "worktree", "add", "-B", branch, newWT, "origin/"+branch); err != nil {
					return nil, 0, fmt.Errorf("create revision worktree from origin/%s: %w: %s", branch, err, tail(out, 300))
				}
			} else {
				if out, err := shWithProfile(p, ctx, mainRepo, "git", "worktree", "add", newWT, branch); err != nil {
					return nil, 0, fmt.Errorf("create revision worktree from %s: %w: %s", branch, err, tail(out, 300))
				}
				if err := restoreCandidatePatch(ctx, p, newWT, loc.ScratchDir, rec); err != nil {
					return nil, 0, err
				}
			}
			wtDir = newWT
		}
	}

	if err := linkFiles(mainRepo, wtDir, p.Links); err != nil {
		return nil, 0, err
	}

	if c.Title == "" || c.Body == "" {
		out, err := shWithProfile(p, ctx, wtDir, "gh", "issue", "view", strconv.Itoa(rec.Issue), "--json", "title,body,url")
		var iss struct{ Title, Body, URL string }
		if err == nil && json.Unmarshal([]byte(out), &iss) == nil {
			if c.Title == "" {
				c.Title = iss.Title
			}
			if c.Body == "" {
				c.Body = iss.Body
			}
			if c.IssueURL == "" {
				c.IssueURL = iss.URL
			}
		}
	}

	// Preserve historical cost separately so per-invocation budget applies cleanly to this revision.
	if c.Cost > 0 || c.CostUnknown > 0 {
		rec.HistoricalCost += c.Cost
		rec.HistoricalUnknown += c.CostUnknown
	}
	c.PriorCost = rec.HistoricalCost
	c.PriorCostUnknown = rec.HistoricalUnknown
	c.Cost = 0
	c.CostUnknown = 0

	source := spec.NoteSource
	if source == "" {
		source = "cli"
	}
	rec.HumanAnnotations = append(rec.HumanAnnotations, HumanAnnotation{
		ID:               newAnnotationID(),
		Text:             note,
		Source:           source,
		CreatedAt:        time.Now().UTC().Format(time.RFC3339),
		AllowScopeChange: spec.AllowScopeChange,
	})
	rec.RevisionCount++
	rec.Branch = branch
	rec.ReviewedTree = ""

	c.Repo = wtDir
	c.Scratch = loc.ScratchDir
	c.Branch = branch
	c.Level = spec.Level
	c.IsRevision = true
	c.AllowScopeChange = spec.AllowScopeChange
	c.Feedback = ""

	if err := SaveRunRecord(loc.ScratchDir, rec); err != nil {
		return nil, 0, fmt.Errorf("save run record: %w", err)
	}
	if err := saveCtxAtomic(loc.ScratchDir, c); err != nil {
		return nil, 0, fmt.Errorf("save ctx: %w", err)
	}

	evPath := filepath.Join(loc.ScratchDir, "events.jsonl")
	evWriter, err := NewEventWriter(evPath, loc.ID, os.Stderr, true)
	if err != nil {
		return nil, 0, fmt.Errorf("open event writer: %w", err)
	}
	var sbCfg SandboxConfig
	if spec.Sandbox != nil {
		sbCfg = *spec.Sandbox
	}
	r, err := NewRun(loc.ID, p, ctx, RunOptions{
		Ctx:        c,
		Events:     evWriter,
		Stats:      NewStatsWriter(statsFile(), loc.ID),
		Record:     rec,
		ScratchDir: loc.ScratchDir,
		Budget:     NewBudget(p.RunLimit, p.SessionLimit),
		Sandbox:    sbCfg,
	})
	if err != nil {
		_ = evWriter.Close()
		return nil, 0, fmt.Errorf("create revision run: %w", err)
	}
	if _, err := ensureRevisionPromptManifest(r); err != nil {
		_ = evWriter.Close()
		return nil, 0, fmt.Errorf("ensure revision prompt manifest: %w", err)
	}
	r.Rounds = max(rec.Rounds, c.Rounds)
	c.Rounds = r.Rounds
	r.Event(map[string]any{
		"event":              "revision-prepared",
		"branch":             branch,
		"pr":                 c.PR,
		"worktree":           wtDir,
		"allow_scope_change": spec.AllowScopeChange,
		"revision_count":     rec.RevisionCount,
		"historical_cost":    rec.HistoricalCost,
	})

	startState := Execute
	if spec.AllowScopeChange || len(c.Files) == 0 {
		startState = Plan
	}
	return r, startState, nil
}

func ensureRevisionPromptManifest(r *Run) (*PromptManifest, error) {
	m, err := ensurePromptManifest(r)
	if err == nil {
		return m, nil
	}
	if !strings.HasPrefix(err.Error(), "manifest ") || !strings.Contains(err.Error(), "mismatch") {
		return nil, err
	}
	// Distinguish a tampered manifest hash (must fail closed) from a legitimate
	// profile/model/prompt override between the original run and a revision.
	if _, loadErr := loadPromptManifest(r.scratchDir); loadErr != nil {
		return nil, loadErr
	}
	notes, notesHash, nerr := readNotesDir(r.Profile.NotesDir, r.Steps)
	if nerr != nil {
		return nil, nerr
	}
	updated, berr := buildPromptManifest(r.Profile, r.Steps, notes, notesHash)
	if berr != nil {
		return nil, berr
	}
	if werr := writePromptManifest(r.scratchDir, updated); werr != nil {
		return nil, werr
	}
	runNotesMu.Lock()
	r.Notes = notes
	runNotesMu.Unlock()
	r.Manifest = updated
	if r.Events != nil {
		r.Events.SetManifestHash(updated.ManifestHash)
	}
	r.Event(map[string]any{"event": "revision-manifest-refreshed", "manifest_hash": updated.ManifestHash})
	return updated, nil
}

func reviseCLI(ctx context.Context, p Profile, sb SandboxConfig, args []string) error {
	var (
		repoArg          string
		issueArg         int
		runID            string
		worktree         string
		pr               string
		note             string
		noteFile         string
		allowScopeChange bool
	)
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--run" && i+1 < len(args):
			runID = args[i+1]
			i++
		case a == "--worktree" && i+1 < len(args):
			worktree = args[i+1]
			i++
		case a == "--pr" && i+1 < len(args):
			pr = args[i+1]
			i++
		case a == "--note" && i+1 < len(args):
			note = args[i+1]
			i++
		case a == "--note-file" && i+1 < len(args):
			noteFile = args[i+1]
			i++
		case a == "--allow-scope-change":
			allowScopeChange = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q\nusage: agent-sm revise <repo> <issue> [--run <run-id>] [--worktree <path>] [--pr <n>] [--note <text> | --note-file <path>] [--allow-scope-change]", a)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) >= 1 {
		repoArg = positional[0]
	}
	if len(positional) >= 2 {
		n, err := strconv.Atoi(positional[1])
		if err != nil || n <= 0 {
			return fmt.Errorf("issue number must be a positive integer, got %q", positional[1])
		}
		issueArg = n
	}
	if runID == "" && (repoArg == "" || issueArg <= 0) {
		return fmt.Errorf("usage: agent-sm revise <repo> <issue> [--run <run-id>] [--worktree <path>] [--pr <n>] [--note <text> | --note-file <path>] [--allow-scope-change]")
	}

	noteSource := "cli"
	if note == "" && noteFile != "" {
		noteSource = "file"
		if noteFile == "-" {
			noteSource = "stdin"
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			note = string(b)
		} else {
			b, err := os.ReadFile(noteFile)
			if err != nil {
				return fmt.Errorf("read note file %s: %w", noteFile, err)
			}
			note = string(b)
		}
	} else if note == "" {
		if info, err := os.Stdin.Stat(); err == nil && (info.Mode()&os.ModeCharDevice) == 0 {
			noteSource = "stdin"
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			note = string(b)
		}
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return fmt.Errorf("revision note is required (use --note, --note-file, or stdin)")
	}

	level := os.Getenv("SM_PUBLISH")
	if level != levelNone && level != levelPR && level != levelMerge {
		return fmt.Errorf("SM_PUBLISH must be empty, pr or merge")
	}

	loc, err := locateRun(LocateRunQuery{
		RunID:  runID,
		Repo:   repoArg,
		Issue:  issueArg,
		PR:     pr,
		Branch: os.Getenv("SM_WORKTREE_BRANCH"),
	})
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) || (pr == "" && worktree == "") {
			return err
		}
		mainRepo := canonicalMainRepo(repoArg)
		if mainRepo == "" {
			mainRepo = filepath.Clean(repoArg)
		}
		id := RunID{Repo: mainRepo, Issue: issueArg, Attempt: 0}
		scratch := runScratch(id)
		if err := os.MkdirAll(scratch, privateDirMode); err != nil {
			return err
		}
		branch := ""
		if worktree != "" {
			if bOut, bErr := shWithProfile(p, ctx, worktree, "git", "symbolic-ref", "--quiet", "--short", "HEAD"); bErr == nil {
				branch = strings.TrimSpace(bOut)
			}
		}
		loc = &LocatedRun{
			ID:         id,
			ScratchDir: scratch,
			Record: &RunRecord{
				SchemaVersion: RunRecordSchemaVersion,
				RunID:         id.String(),
				Attempt:       id.Attempt,
				Repo:          mainRepo,
				Issue:         issueArg,
				Branch:        branch,
				PR:            pr,
			},
			Ctx: &Ctx{
				Repo:   mainRepo,
				Issue:  issueArg,
				Branch: branch,
				PR:     pr,
			},
		}
	}

	r, startState, err := prepareRevision(ctx, p, loc, RevisionSpec{
		Worktree:         worktree,
		PR:               pr,
		Note:             note,
		NoteSource:       noteSource,
		AllowScopeChange: allowScopeChange,
		Level:            level,
		Sandbox:          &sb,
	})
	if err != nil {
		return err
	}
	if r.Events != nil {
		defer r.Events.Close()
	}

	exit := run(r, startState)
	followUp(r, exit)
	if err := writeSessionMarkdown(r, exit, time.Now().UTC()); err != nil {
		r.Event(map[string]any{"event": "session-md-error", "err": err.Error()})
	}
	if p.Management.Mode == "service" && exit != Ready {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		m, merr := newManager(dctx, r.Ctx.Repo, p)
		if merr == nil {
			merr = m.deactivate(dctx, r.Ctx.Issue, string(exit))
		}
		if merr != nil {
			r.Ctx.ManagementError = merr.Error()
			r.Event(map[string]any{"event": "management-deactivation-failed", "err": merr.Error()})
		}
		cancel()
	}
	cleanupWorktree(r)
	snap := r.Budget.Snapshot()
	r.Event(map[string]any{
		"event":                      "exit",
		"exit":                       string(exit),
		"pr":                         r.Ctx.PR,
		"branch":                     r.Ctx.Branch,
		"cost_usd":                   snap.Spent,
		"usage":                      snap.Spent,
		"usage_unit":                 p.unit(),
		"sessions_with_unknown_cost": snap.Unknown,
	})
	if exit == Errored || exit == Stopped {
		return fmt.Errorf("revision ended with %s", exit)
	}
	return nil
}
