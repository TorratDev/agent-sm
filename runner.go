package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job is one issue to process, started from the web page.
type Job struct {
	RunID            RunID             `json:"run_id"`
	Attempt          int               `json:"attempt,omitempty"`
	Issue            int               `json:"issue"`
	IssueRef         IssueRef          `json:"issue_ref,omitzero"`
	Repo             string            `json:"repo,omitempty"`
	Publish          string            `json:"publish"` // "" (local only) or "pr"; merge is CLI-only
	Budget           string            `json:"budget"`
	Models           map[string]string `json:"models,omitempty"` // state -> model chosen on the page
	Started          string            `json:"started,omitempty"`
	Worktree         string            `json:"worktree,omitempty"`
	Exit             string            `json:"exit,omitempty"`
	Err              string            `json:"err,omitempty"`
	Provider         string            `json:"provider,omitempty"`
	Base             string            `json:"base,omitempty"`
	Branch           string            `json:"branch,omitempty"`
	Profile          *Profile          `json:"-"`
	Management       string            `json:"management,omitempty"`
	IsRevision       bool              `json:"is_revision,omitempty"`
	RevisionNote     string            `json:"revision_note,omitempty"`
	AllowScopeChange bool              `json:"allow_scope_change,omitempty"`
	PR               string            `json:"pr,omitempty"`
	// Replay fields (when ReplayOf != ""):
	StartState           string         `json:"start_state,omitempty"`
	StopAfterState       string         `json:"stop_after_state,omitempty"`
	ReplayOf             string         `json:"replay_of,omitempty"`
	BudgetPolicy         string         `json:"budget_policy,omitempty"`
	BudgetExtend         float64        `json:"budget_extend,omitempty"`
	CtxPatch             map[string]any `json:"ctx_patch,omitempty"`
	DryRun               bool           `json:"dry_run,omitempty"`
	Confirm              bool           `json:"confirm,omitempty"`
	IdempotencyKey       string         `json:"idempotency_key,omitempty"`
	ExpectedManifestHash string         `json:"expected_manifest_hash,omitempty"`
	ExpectedTreeHash     string         `json:"expected_tree_hash,omitempty"`
}

// EffectiveIssueRef returns the canonical IssueRef for j, falling back to GitHub integer Issue.
func (j Job) EffectiveIssueRef() IssueRef {
	if !j.IssueRef.IsZero() {
		return j.IssueRef.Normalized()
	}
	if j.Issue > 0 {
		return GitHubIssueRef(j.Issue)
	}
	return IssueRef{}
}

// Runner runs queued jobs, each as `agent-sm <worktree> <issue>` in its own worktree and
// process group so Stop can end the whole run (claude, probes and all). Jobs run at once up to
// the free slots, which every repository's runner shares; one issue never runs twice at once.
type Runner struct {
	repo, self, stats string
	profile           Profile
	sandbox           SandboxConfig
	root              context.Context
	slots             *slots // shared across runners; nil means one job at a time
	mu                sync.Mutex
	idle              *sync.Cond // signalled when a job finishes
	wt                sync.Mutex // git worktree add/fetch in one repository, one at a time
	queue             []Job
	running           []*Job
	cmds              map[*Job]*exec.Cmd
	stopped           map[*Job]bool
	history           []Job
	batch             []int // the issues started together: reset when a run is requested while nothing is queued or running
	working           bool
	run               func(*Job) // runs one job; nil means runOne. Tests replace it to drive the scheduler without processes.
}

var (
	budgetRe       = regexp.MustCompile(`^\d+(\.\d+)?$`)
	modelRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9._/#\-]{0,127}$`)
	worktreeNameRe = regexp.MustCompile(`^([1-9][0-9]*)-sm(?:-[1-9][0-9]*)?$`)
)

// agentModels is each agent state's current default model, for the page's pickers.
func agentModels() map[string]string {
	return agentModelsFor(settings)
}

func agentModelsFor(profile Profile) map[string]string {
	m := map[string]string{}
	for _, st := range steps {
		if st.Role != "" {
			m[st.Name] = profile.model(st)
		}
	}
	return m
}

func (r *Runner) enqueueLocked(jobs []Job) {
	if r.slots == nil {
		r.slots = newSlots(1)
	}
	if r.idle == nil {
		r.idle = sync.NewCond(&r.mu)
		r.cmds, r.stopped = map[*Job]*exec.Cmd{}, map[*Job]bool{}
	}
	if len(r.queue) == 0 && len(r.running) == 0 {
		r.batch = nil
	}
	for _, j := range jobs {
		if !slices.Contains(r.batch, j.Issue) {
			r.batch = append(r.batch, j.Issue)
		}
	}
	r.queue = append(r.queue, jobs...)
	if !r.working {
		r.working = true
		go r.loop()
	}
}

func (r *Runner) Enqueue(jobs []Job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enqueueLocked(jobs)
}

func (r *Runner) jobsConflict(a, b *Job) bool {
	ar := a.Repo
	if ar == "" {
		ar = r.repo
	}
	br := b.Repo
	if br == "" {
		br = r.repo
	}
	if a.Issue > 0 && b.Issue > 0 && a.Issue == b.Issue && ar == br {
		return true
	}
	if a.Worktree != "" && b.Worktree != "" && filepath.Clean(a.Worktree) == filepath.Clean(b.Worktree) {
		return true
	}
	if a.PR != "" && b.PR != "" && a.PR == b.PR {
		return true
	}
	if a.ReplayOf != "" && b.ReplayOf != "" && a.ReplayOf == b.ReplayOf {
		return true
	}
	return false
}

func (r *Runner) hasActiveLockLocked(repo string, issue int, worktree, pr, replayOf string) bool {
	probe := &Job{Repo: repo, Issue: issue, Worktree: worktree, PR: pr, ReplayOf: replayOf}
	for _, x := range r.running {
		if r.jobsConflict(x, probe) {
			return true
		}
	}
	for i := range r.queue {
		if r.jobsConflict(&r.queue[i], probe) {
			return true
		}
	}
	return false
}

// HasActiveLock reports whether any queued or running job conflicts with the given issue, worktree, PR, or replay source.
func (r *Runner) HasActiveLock(repo string, issue int, worktree, pr, replayOf string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hasActiveLockLocked(repo, issue, worktree, pr, replayOf)
}

// EnqueueReplayIfUnlocked atomically checks active locks and enqueues job under r.mu.
func (r *Runner) EnqueueReplayIfUnlocked(job Job, repo string, issue int, worktree, pr, runID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasActiveLockLocked(repo, issue, worktree, pr, runID) {
		return false
	}
	r.enqueueLocked([]Job{job})
	return true
}

// next is the index of the first queued job that does not conflict with any running job, or -1. Holds r.mu.
func (r *Runner) next() int {
	for i := range r.queue {
		j := &r.queue[i]
		if !slices.ContainsFunc(r.running, func(x *Job) bool {
			return r.jobsConflict(x, j)
		}) {
			return i
		}
	}
	return -1
}

func (r *Runner) effectiveProfile() Profile {
	if r != nil && r.profile.Provider != "" {
		return r.profile
	}
	return settings
}

func (r *Runner) effectiveSandbox() SandboxConfig {
	if r != nil && (r.sandbox.Mode != "" || r.sandbox.Off || r.sandbox.Image != "") {
		return r.sandbox
	}
	return defaultSandboxConfig()
}

func (r *Runner) effectiveRoot() context.Context {
	if r != nil && r.root != nil {
		return r.root
	}
	return context.Background()
}

// loop starts queued jobs as slots free up, until the queue is empty.
func (r *Runner) loop() {
	for {
		r.mu.Lock()
		for len(r.queue) > 0 && r.next() < 0 { // only issues already running are queued
			r.idle.Wait()
		}
		if len(r.queue) == 0 {
			r.working = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		r.slots.acquire()
		r.mu.Lock()
		i := r.next()
		if i < 0 { // Stop emptied the queue, or a job for the same issue started meanwhile
			r.mu.Unlock()
			r.slots.release()
			continue
		}
		j := new(Job)
		*j = r.queue[i]
		r.queue = slices.Delete(r.queue, i, i+1)
		j.Started = time.Now().Format(time.RFC3339)
		if j.Repo == "" {
			j.Repo = r.repo
		}
		r.running = append(r.running, j)
		run := r.runOne
		if r.run != nil {
			run = r.run
		}
		r.mu.Unlock()
		go func() {
			defer r.slots.release()
			run(j)
			r.mu.Lock()
			r.running = slices.DeleteFunc(r.running, func(x *Job) bool { return x == j })
			delete(r.cmds, j)
			delete(r.stopped, j)
			r.history = append(r.history, *j)
			if len(r.history) > 30 {
				r.history = r.history[1:]
			}
			r.idle.Broadcast()
			r.mu.Unlock()
		}()
	}
}

// slots bounds how many jobs run at once; the page can change the bound while jobs run.
type slots struct {
	mu          sync.Mutex
	free        *sync.Cond
	limit, used int
}

func newSlots(limit int) *slots {
	s := &slots{limit: max(1, limit)}
	s.free = sync.NewCond(&s.mu)
	return s
}

func (s *slots) acquire() {
	s.mu.Lock()
	for s.used >= s.limit {
		s.free.Wait()
	}
	s.used++
	s.mu.Unlock()
}

func (s *slots) release() { s.mu.Lock(); s.used--; s.free.Broadcast(); s.mu.Unlock() }

// resize changes the bound; lowering it lets running jobs finish and holds new ones back.
func (s *slots) resize(limit int) {
	s.mu.Lock()
	s.limit = max(1, limit)
	s.free.Broadcast()
	s.mu.Unlock()
}

func (s *slots) size() int {
	if s == nil {
		return 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

func (r *Runner) set(f func()) { r.mu.Lock(); f(); r.mu.Unlock() }

func (r *Runner) worktreeRoot() string {
	return filepath.Join(filepath.Dir(r.repo), filepath.Base(r.repo)+"-worktrees")
}

// leftovers lists the issues whose worktree from an earlier run is still there.
func (r *Runner) leftovers() []int {
	out := []int{}
	dirs, _ := filepath.Glob(filepath.Join(r.worktreeRoot(), "*-sm*"))
	for _, d := range dirs {
		match := worktreeNameRe.FindStringSubmatch(filepath.Base(d))
		if match != nil {
			if n, err := strconv.Atoi(match[1]); err == nil && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

// worktreeAt reserves a fresh branch and worktree without touching earlier attempts.
func (r *Runner) worktreeAt(n int, base string, links []string) (string, string, error) {
	p := r.effectiveProfile()
	ctx := r.effectiveRoot()
	branch, dir, err := nextIssueBranch(ctx, p, r.repo, n, r.worktreeRoot())
	if err != nil {
		return "", "", err
	}
	if strings.HasPrefix(base, "origin/") {
		if out, err := shWithProfile(p, ctx, r.repo, "git", "fetch", "--", "origin", strings.TrimPrefix(base, "origin/")); err != nil {
			return "", "", fmt.Errorf("fetch base: %s", tail(out, 300))
		}
	}
	if out, err := shWithProfile(p, ctx, r.repo, "git", "worktree", "add", "-b", branch, dir, base); err != nil {
		return "", "", fmt.Errorf("git worktree add: %s", tail(out, 300))
	}
	if err := linkFiles(r.repo, dir, links); err != nil {
		return "", "", err
	}
	return dir, branch, nil
}

// linkFiles symlinks gitignored files (profile links plus SM_LINKS) from the main checkout into dir;
// a file the checkout does not have is skipped. Without the symlink privilege (Windows) it hard-links.
func linkFiles(repo, dir string, links []string) error {
	for _, f := range linkNames(links) {
		src, dst := filepath.Join(repo, f), filepath.Join(dir, f)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if _, err := os.Lstat(dst); err == nil {
			continue // tracked in the branch, or listed twice
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("link %s: %w", f, err)
		}
		if err := os.Symlink(src, dst); err != nil {
			if err2 := os.Link(src, dst); err2 != nil {
				return fmt.Errorf("link %s: %w", f, errors.Join(err, err2))
			}
		}
	}
	return nil
}

// linkNames is the profile's links plus SM_LINKS.
func linkNames(links []string) []string {
	var out []string
	for _, f := range append(slices.Clone(links), strings.Split(os.Getenv("SM_LINKS"), ",")...) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (j *Job) scratch() string {
	if j.RunID.Validate() == nil {
		return runScratch(j.RunID)
	}
	attempt := j.Attempt
	if a, ok := issueBranchAttempt(j.Branch); ok {
		attempt = a
	}
	return runScratch(RunID{Repo: j.Repo, Issue: j.Issue, Attempt: attempt})
}

func childEnv(j *Job, stats string, baseProfile Profile) []string {
	skip := map[string]bool{
		"SM_SCRATCH": true, "SM_EVENTS": true, "SM_PUBLISH": true, "SM_AUDIT": true,
		"SM_BUDGET": true, "SM_STATS": true, "SM_RESOLVED_CONFIG": true,
		"SM_WORKTREE_BASE": true, "SM_WORKTREE_BRANCH": true,
		"SM_RUN_ID": true, "SM_RUN_REPO": true, "SM_RUN_ATTEMPT": true,
	}
	var env []string
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); !skip[k] {
			env = append(env, e)
		}
	}
	env = append(env, "SM_STATS="+stats)
	if j.Publish == levelPR {
		env = append(env, "SM_PUBLISH=pr")
	}
	if j.Budget != "" {
		env = append(env, "SM_BUDGET="+j.Budget)
	}
	for state, m := range j.Models { // appended last, so the page's choice wins over the server's environment
		env = append(env, "SM_MODEL_"+strings.ToUpper(state)+"="+m)
	}
	p := baseProfile
	if j.Profile != nil {
		p = *j.Profile
	}
	models := map[string]string{}
	for state, m := range p.Models {
		models[state] = m
	}
	for state, m := range j.Models {
		models[state] = m
	}
	p.Models = models
	b, _ := json.Marshal(p)
	id := j.RunID
	if id.Validate() != nil {
		attempt := j.Attempt
		if a, ok := issueBranchAttempt(j.Branch); ok {
			attempt = a
		}
		id = RunID{Repo: j.Repo, Issue: j.Issue, Attempt: attempt}
	}
	scratch := runScratch(id)
	env = append(env,
		"SM_RESOLVED_CONFIG="+string(b),
		"SM_WORKTREE_BASE="+j.Base,
		"SM_WORKTREE_BRANCH="+j.Branch,
		"SM_SCRATCH="+scratch,
		"SM_EVENTS="+filepath.Join(scratch, "events.jsonl"),
		"SM_RUN_REPO="+id.Repo,
		"SM_RUN_ATTEMPT="+strconv.Itoa(id.Attempt),
		"SM_RUN_ID="+id.String(),
	)
	if os.Getenv("CARGO_TARGET_DIR") == "" { // one build cache per repository, so a new worktree does not compile from scratch
		env = append(env, "CARGO_TARGET_DIR="+filepath.Join(filepath.Dir(runScratch(RunID{Repo: id.Repo, Issue: 1})), "cargo-target"))
	}
	return env
}

func (r *Runner) runOne(j *Job) {
	if j.Repo == "" {
		j.Repo = r.repo
	}
	if err := sandboxPreflight(r.effectiveSandbox()); err != nil { // fail the job here, not at its first agent step
		r.set(func() { j.Err = err.Error() })
		return
	}
	p := r.effectiveProfile()
	if j.Profile != nil {
		p = *j.Profile
	}
	if j.ReplayOf != "" {
		r.runReplay(j, p)
		return
	}
	if j.IsRevision {
		scratch := j.scratch()
		if err := os.MkdirAll(scratch, privateDirMode); err != nil {
			r.set(func() { j.Err = err.Error() })
			return
		}
		eventsPath := filepath.Join(scratch, "events.jsonl")
		logf, err := os.OpenFile(filepath.Join(scratch, "run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, privateFileMode)
		if err != nil {
			r.set(func() { j.Err = err.Error() })
			return
		}
		if err := logf.Chmod(privateFileMode); err != nil {
			_ = logf.Close()
			r.set(func() { j.Err = err.Error() })
			return
		}
		defer logf.Close()
		args := []string{"revise", r.repo, strconv.Itoa(j.Issue), "--note", j.RevisionNote}
		if j.RunID.Validate() == nil {
			args = append(args, "--run", j.RunID.String())
		}
		if j.Worktree != "" {
			args = append(args, "--worktree", j.Worktree)
		}
		if j.PR != "" {
			args = append(args, "--pr", j.PR)
		}
		if j.AllowScopeChange {
			args = append(args, "--allow-scope-change")
		}
		cmd := exec.Command(r.self, args...)
		cmd.Env = childEnv(j, r.stats, r.effectiveProfile())
		cmd.Stdout, cmd.Stderr = logf, logf
		setProcessGroup(cmd)
		r.mu.Lock()
		if r.stopped[j] {
			j.Exit = "stopped"
			r.mu.Unlock()
			return
		}
		err = cmd.Start()
		if err != nil {
			j.Err = err.Error()
		} else if r.cmds != nil {
			r.cmds[j] = cmd
		}
		r.mu.Unlock()
		if err != nil {
			return
		}
		cmd.Wait()
		exit := "died"
		diagnostic := ""
		for _, l := range readLines(eventsPath, 1<<20) {
			var e struct {
				Exit, Management string
				ManagementError  string `json:"management_error"`
				Err              string
				Issue            int
			}
			if !json_unmarshal(l, &e) {
				continue
			}
			if e.Err != "" {
				diagnostic = e.Err
				if e.Issue > 0 && e.Issue != j.Issue {
					diagnostic += fmt.Sprintf(" (#%d)", e.Issue)
				}
			}
			if e.Exit != "" {
				exit = e.Exit
			}
			if e.ManagementError != "" {
				r.set(func() { j.Management = e.ManagementError })
			} else if e.Management != "" {
				r.set(func() { j.Management = e.Management })
			}
		}
		r.set(func() {
			j.Exit = exit
			if j.Err == "" && (exit == "died" || exit == string(Errored)) {
				j.Err = diagnostic
			}
		})
		return
	}
	ctx := r.effectiveRoot()
	out, err := shWithProfile(p, ctx, r.repo, "gh", "issue", "view", strconv.Itoa(j.Issue), "--json", "body")
	var issue struct{ Body string }
	if err != nil || json.Unmarshal([]byte(out), &issue) != nil {
		r.set(func() { j.Err = "cannot read issue metadata before creating worktree" })
		return
	}
	meta, err := issueMetadata(issue.Body)
	if err != nil {
		r.set(func() { j.Err = err.Error() })
		return
	}
	base := p.Base
	if meta.Base != "" {
		base = meta.Base
	}
	r.set(func() { j.Base = base })
	r.wt.Lock()
	wt, branch, err := r.worktreeAt(j.Issue, base, p.Links)
	r.wt.Unlock()
	if err != nil {
		r.set(func() { j.Err = err.Error() })
		return
	}
	attempt, _ := issueBranchAttempt(branch)
	mainRepo := canonicalMainRepo(r.repo)
	if mainRepo == "" {
		mainRepo = r.repo
	}
	runID := RunID{Repo: mainRepo, Issue: j.Issue, Attempt: attempt}
	r.set(func() {
		j.Worktree, j.Branch = wt, branch
		j.Attempt, j.RunID = attempt, runID
	})
	scratch := j.scratch()
	if err := os.MkdirAll(scratch, privateDirMode); err != nil {
		r.set(func() { j.Err = err.Error() })
		return
	}
	eventsPath := filepath.Join(scratch, "events.jsonl")
	if _, err := os.Stat(eventsPath); err == nil {
		archive := filepath.Join(scratch, "events-"+time.Now().Format("20060102-150405")+".jsonl")
		if err := os.Rename(eventsPath, archive); err != nil {
			r.set(func() { j.Err = err.Error() })
			return
		}
	}
	logf, err := createPrivateLog(filepath.Join(scratch, "run.log"))
	if err != nil {
		r.set(func() { j.Err = err.Error() })
		return
	}
	defer logf.Close()
	cmd := exec.Command(r.self, wt, strconv.Itoa(j.Issue))
	cmd.Env = childEnv(j, r.stats, r.effectiveProfile())
	cmd.Stdout, cmd.Stderr = logf, logf
	setProcessGroup(cmd)
	r.mu.Lock()
	if r.stopped[j] { // stopped while the worktree was being made
		j.Exit = "stopped"
		r.mu.Unlock()
		return
	}
	err = cmd.Start()
	if err != nil {
		j.Err = err.Error()
	} else if r.cmds != nil {
		r.cmds[j] = cmd
	}
	r.mu.Unlock()
	if err != nil {
		return
	}
	cmd.Wait()
	exit := "died" // no exit event: the process ended abnormally
	diagnostic := ""
	for _, l := range readLines(eventsPath, 1<<20) {
		var e struct {
			Exit, Management string
			ManagementError  string `json:"management_error"`
			Err              string
			Issue            int
		}
		if !json_unmarshal(l, &e) {
			continue
		}
		if e.Err != "" {
			diagnostic = e.Err
			if e.Issue > 0 && e.Issue != j.Issue {
				diagnostic += fmt.Sprintf(" (#%d)", e.Issue)
			}
		}
		if e.Exit != "" {
			exit = e.Exit
			r.set(func() {
				j.Management = e.Management
				if e.ManagementError != "" {
					j.Err = "Synchronization incomplete: " + e.ManagementError
				}
			})
		}
	}
	r.mu.Lock()
	if r.stopped[j] {
		exit = "stopped"
	}
	j.Exit = exit
	if j.Err == "" && exit != string(Ready) && exit != "stopped" {
		j.Err = diagnostic
	}
	r.mu.Unlock()
	if p.Management.Mode == "service" && exit != string(Ready) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m, err := newManager(ctx, r.repo, p)
		if err == nil {
			err = m.deactivate(ctx, j.Issue, exit)
		}
		if err != nil {
			r.set(func() { j.Err = "synchronization deactivation failed: " + err.Error() })
		}
	}
}

// Stop clears the queue and ends every running job's whole process group.
func (r *Runner) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = nil
	for _, j := range r.running {
		r.stopped[j] = true
		if cmd := r.cmds[j]; cmd != nil && cmd.Process != nil {
			_ = killProcessGroup(cmd.Process.Pid, syscall.SIGTERM)
		}
	}
	if r.idle != nil {
		r.idle.Broadcast()
	}
}

// CancelRun cancels a queued or running job matching id without stopping other jobs.
func (r *Runner) CancelRun(id RunID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	idRepo := filepath.Clean(id.Repo)
	idCanon := canonicalMainRepo(id.Repo)
	matches := func(j *Job) bool {
		if filepath.Clean(j.RunID.Repo) == idRepo && j.RunID.Issue == id.Issue && j.RunID.Attempt == id.Attempt {
			return true
		}
		if id.Issue <= 0 || j.Issue != id.Issue || j.Attempt != id.Attempt {
			return false
		}
		return id.Repo == "" || filepath.Clean(j.Repo) == idRepo || canonicalMainRepo(j.Repo) == idCanon
	}
	cancelled := false
	for i := len(r.queue) - 1; i >= 0; i-- {
		j := r.queue[i]
		if matches(&j) {
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			cancelled = true
		}
	}
	for _, j := range r.running {
		if matches(j) {
			if r.stopped == nil {
				r.stopped = map[*Job]bool{}
			}
			r.stopped[j] = true
			if cmd := r.cmds[j]; cmd != nil && cmd.Process != nil {
				_ = killProcessGroup(cmd.Process.Pid, syscall.SIGTERM)
			}
			cancelled = true
		}
	}
	if cancelled && r.idle != nil {
		r.idle.Broadcast()
	}
	return cancelled
}

func (r *Runner) Snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	running := []Job{}
	for _, j := range r.running {
		running = append(running, *j)
	}
	p := r.effectiveProfile()
	return map[string]any{"can_run": true, "repo": r.repo, "leftover": r.leftovers(), "provider": p.Provider,
		"models": agentModelsFor(p), "session_limit": p.SessionLimit, "usage_unit": p.unit(),
		"running": running, "concurrency": r.slots.size(), "queued": append([]Job{}, r.queue...), "history": append([]Job{}, r.history...), "batch": append([]int{}, r.batch...)}
}
