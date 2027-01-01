package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// allowedCtxPatchFields is the strict allowlist of Ctx fields an operator may patch on replay.
// Security-sensitive fields (Repo, Scratch, Base, Branch, Level, Files, RunBudget, Cost, Proposal, rejected, etc.)
// are intentionally excluded and always rejected.
var allowedCtxPatchFields = map[string]bool{
	"feedback":     true,
	"objective":    true,
	"points":       true,
	"verification": true,
	"evidence":     true,
}

// validateCtxPatch ensures every key in patch is allowlisted and has the expected type.
func validateCtxPatch(patch map[string]any) error {
	for rawKey, val := range patch {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if !allowedCtxPatchFields[key] {
			return fmt.Errorf("ctx patch field %q is not allowlisted", rawKey)
		}
		switch key {
		case "points":
			switch v := val.(type) {
			case []string:
			case []any:
				for i, item := range v {
					if _, ok := item.(string); !ok {
						return fmt.Errorf("ctx patch field %q[%d] must be a string", rawKey, i)
					}
				}
			default:
				return fmt.Errorf("ctx patch field %q must be an array of strings", rawKey)
			}
		default:
			if _, ok := val.(string); !ok {
				return fmt.Errorf("ctx patch field %q must be a string", rawKey)
			}
		}
	}
	return nil
}

// applyCtxPatch validates and applies allowlisted Ctx fields onto c.
func applyCtxPatch(c *Ctx, patch map[string]any) error {
	if len(patch) == 0 {
		return nil
	}
	if c == nil {
		return fmt.Errorf("nil Ctx")
	}
	if err := validateCtxPatch(patch); err != nil {
		return err
	}
	for rawKey, val := range patch {
		switch strings.ToLower(strings.TrimSpace(rawKey)) {
		case "feedback":
			c.Feedback = val.(string)
		case "objective":
			c.Objective = val.(string)
		case "verification":
			c.Verification = val.(string)
		case "evidence":
			c.Evidence = val.(string)
		case "points":
			switch v := val.(type) {
			case []string:
				c.Points = append([]string(nil), v...)
			case []any:
				pts := make([]string, 0, len(v))
				for _, item := range v {
					pts = append(pts, item.(string))
				}
				c.Points = pts
			}
		}
	}
	return nil
}

// applyReplayBudgetPolicy applies preserve, extend, or reset budget policy to c.
func applyReplayBudgetPolicy(c *Ctx, policy string, extend float64) error {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", "preserve":
		return nil
	case "extend":
		if extend <= 0 {
			return fmt.Errorf("budget_extend must be > 0 when budget_policy is extend")
		}
		if c.RunBudget <= 0 {
			c.RunBudget = c.Cost + extend
		} else {
			c.RunBudget += extend
		}
		return nil
	case "reset":
		c.PriorCost += c.Cost
		c.PriorCostUnknown += c.CostUnknown
		c.Cost = 0
		c.CostUnknown = 0
		return nil
	default:
		return fmt.Errorf("unsupported budget_policy %q (must be preserve, extend, or reset)", policy)
	}
}

func nextAttemptForIssue(root, repo string, issue, minAttempt int) int {
	maxAttempt := minAttempt
	cleanRepo := filepath.Clean(repo)
	for id := range runDirs(root) {
		if id.Issue == issue && filepath.Clean(id.Repo) == cleanRepo && id.Attempt > maxAttempt {
			maxAttempt = id.Attempt
		}
	}
	return maxAttempt + 1
}

func copyFileIfExists(src, dst string) (bool, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), privateDirMode); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "copy-*.tmp")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(privateFileMode); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return false, err
	}
	cleanup = false
	return true, nil
}

func (r *Runner) runReplay(j *Job, p Profile) {
	srcID, err := ParseRunID(j.ReplayOf)
	if err != nil {
		r.set(func() { j.Err = "invalid replay_of: " + err.Error() })
		return
	}
	srcDir := runScratch(srcID)

	r.wt.Lock()
	srcRec, recErr := LoadRunRecord(srcDir)
	if recErr != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = "load source run.json: " + recErr.Error() })
		return
	}
	srcCtx, ok := readCtxFile(srcDir)
	if !ok {
		r.wt.Unlock()
		r.set(func() { j.Err = "load source ctx.json: missing or invalid" })
		return
	}
	if j.ExpectedManifestHash != "" {
		m, merr := loadPromptManifest(srcDir)
		if merr != nil {
			r.wt.Unlock()
			r.set(func() { j.Err = "load source manifest.json: " + merr.Error() })
			return
		}
		if m.ManifestHash != j.ExpectedManifestHash {
			r.wt.Unlock()
			r.set(func() {
				j.Err = fmt.Sprintf("stale manifest hash: got %s, want %s", m.ManifestHash, j.ExpectedManifestHash)
			})
			return
		}
	}
	if j.ExpectedTreeHash != "" && srcRec.CandidateTree != "" && srcRec.CandidateTree != j.ExpectedTreeHash {
		r.wt.Unlock()
		r.set(func() {
			j.Err = fmt.Sprintf("stale candidate tree hash: got %s, want %s", srcRec.CandidateTree, j.ExpectedTreeHash)
		})
		return
	}

	wt := j.Worktree
	if wt == "" {
		wt = srcCtx.Repo
	}
	if wt == "" {
		r.wt.Unlock()
		r.set(func() { j.Err = "replay worktree is empty" })
		return
	}
	if fi, serr := os.Stat(wt); serr != nil || !fi.IsDir() {
		r.wt.Unlock()
		r.set(func() { j.Err = fmt.Sprintf("replay worktree %q does not exist", wt) })
		return
	}

	mainRepo := canonicalMainRepo(r.repo)
	if mainRepo == "" {
		mainRepo = srcID.Repo
	}
	newAttempt := nextAttemptForIssue(scratchRoot(), mainRepo, j.Issue, srcID.Attempt)
	newID := RunID{Repo: mainRepo, Issue: j.Issue, Attempt: newAttempt}
	newScratch := runScratch(newID)
	if err := os.MkdirAll(newScratch, privateDirMode); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = err.Error() })
		return
	}

	newCtx := *srcCtx
	if err := applyCtxPatch(&newCtx, j.CtxPatch); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = err.Error() })
		return
	}
	if err := applyReplayBudgetPolicy(&newCtx, j.BudgetPolicy, j.BudgetExtend); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = err.Error() })
		return
	}
	branch := j.Branch
	if branch == "" {
		branch = newCtx.Branch
	}
	if branch == "" {
		branch = srcRec.Branch
	}
	newCtx.Repo = wt
	newCtx.Scratch = newScratch
	newCtx.Branch = branch

	newRec := *srcRec
	newRec.SchemaVersion = RunRecordSchemaVersion
	newRec.RunID = newID.String()
	newRec.ReplayOf = j.ReplayOf
	newRec.Attempt = newAttempt
	newRec.Repo = filepath.Clean(newID.Repo)
	newRec.Branch = branch
	newRec.Rounds = newCtx.Rounds
	if strings.EqualFold(j.BudgetPolicy, "reset") {
		newRec.Visits = nil
	}

	if err := saveCtxAtomic(newScratch, &newCtx); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = "save replay ctx.json: " + err.Error() })
		return
	}
	if err := SaveRunRecord(newScratch, &newRec); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = "save replay run.json: " + err.Error() })
		return
	}
	if srcRec.DiffArtifact != "" {
		_, _ = copyFileIfExists(filepath.Join(srcDir, srcRec.DiffArtifact), filepath.Join(newScratch, srcRec.DiffArtifact))
	}
	if _, err := copyFileIfExists(filepath.Join(srcDir, "manifest.json"), filepath.Join(newScratch, "manifest.json")); err != nil {
		r.wt.Unlock()
		r.set(func() { j.Err = "copy manifest.json: " + err.Error() })
		return
	}
	r.wt.Unlock()

	r.set(func() {
		j.RunID = newID
		j.Attempt = newAttempt
		j.Worktree = wt
		j.Branch = branch
	})

	eventsPath := filepath.Join(newScratch, "events.jsonl")
	logf, err := createPrivateLog(filepath.Join(newScratch, "run.log"))
	if err != nil {
		r.set(func() { j.Err = err.Error() })
		return
	}
	defer logf.Close()

	args := []string{wt, strconv.Itoa(j.Issue), "--from", j.StartState}
	if j.StopAfterState != "" {
		args = append(args, "--stop-after", j.StopAfterState)
	}
	if j.ExpectedManifestHash != "" {
		args = append(args, "--expected-manifest-hash", j.ExpectedManifestHash)
	}
	if j.ExpectedTreeHash != "" {
		args = append(args, "--expected-tree-hash", j.ExpectedTreeHash)
	}
	if j.Confirm {
		args = append(args, "--confirm")
	}
	if j.IdempotencyKey != "" {
		args = append(args, "--idempotency-key", j.IdempotencyKey)
	}

	cmd := exec.Command(r.self, args...)
	prof, perr := loadRunProfile(srcDir)
	if perr != nil {
		prof = r.effectiveProfile()
	}
	env := childEnv(j, r.stats, prof)
	if j.Confirm {
		env = append(env, "SM_REPLAY_CONFIRMED=1")
	}
	if strings.EqualFold(j.BudgetPolicy, "reset") {
		env = append(env, "SM_REPLAY_RESET_VISITS=1")
	}
	cmd.Env = env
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
	_ = cmd.Wait()

	exit := "died"
	diagnostic := ""
	for _, l := range readLines(eventsPath, 1<<20) {
		var e struct {
			Exit, Err string
			Issue     int
		}
		if !json_unmarshal(l, &e) {
			continue
		}
		if e.Err != "" {
			diagnostic = e.Err
		}
		if e.Exit != "" {
			exit = e.Exit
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
}

type replayRequest struct {
	StartState           string         `json:"start_state"`
	StopAfterState       string         `json:"stop_after_state,omitempty"`
	BudgetPolicy         string         `json:"budget_policy,omitempty"`
	BudgetExtend         float64        `json:"budget_extend,omitempty"`
	CtxPatch             map[string]any `json:"ctx_patch,omitempty"`
	DryRun               *bool          `json:"dry_run,omitempty"`
	Confirm              bool           `json:"confirm,omitempty"`
	IdempotencyKey       string         `json:"idempotency_key,omitempty"`
	ExpectedManifestHash string         `json:"expected_manifest_hash,omitempty"`
	ExpectedTreeHash     string         `json:"expected_tree_hash,omitempty"`
	Worktree             string         `json:"worktree,omitempty"`
}

const (
	replayIdempotencyTTL        = 24 * time.Hour
	replayIdempotencyMaxEntries = 512
)

type replayIdempotencyEntry struct {
	ReplayOf   string
	StartState string
	StopAfter  string
	Status     int
	Body       map[string]any
	CreatedAt  time.Time
}

var (
	replayIdempotencyMu    sync.Mutex
	replayIdempotencyCache = map[string]replayIdempotencyEntry{}
)

func pruneReplayIdempotencyLocked(now time.Time) {
	for k, ent := range replayIdempotencyCache {
		if ent.CreatedAt.IsZero() || now.Sub(ent.CreatedAt) > replayIdempotencyTTL {
			delete(replayIdempotencyCache, k)
		}
	}
	for len(replayIdempotencyCache) >= replayIdempotencyMaxEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, ent := range replayIdempotencyCache {
			if first || ent.CreatedAt.Before(oldestTime) {
				oldestKey, oldestTime, first = k, ent.CreatedAt, false
			}
		}
		if first {
			break
		}
		delete(replayIdempotencyCache, oldestKey)
	}
}

func handleRunReplay(w http.ResponseWriter, r *http.Request, id RunID, dir, root string, baseProfile Profile, allowedRoots []string, runnerFor func(string) (*Runner, error), authValid func(*http.Request) bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if authValid == nil || !authValid(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	var req replayRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPIArtifactBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "invalid replay request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid replay request: trailing data", http.StatusBadRequest)
		return
	}

	startState, ok := parseStateName(req.StartState)
	if !ok || startState < Plan {
		http.Error(w, "start_state must be one of: "+strings.Join(stateNames()[Plan:], ", "), http.StatusBadRequest)
		return
	}
	stopAfterName := req.StopAfterState
	if stopAfterName == "" {
		stopAfterName = req.StartState // default to single-node replay
	}
	stopState, ok := parseStateName(stopAfterName)
	if !ok || stopState < Plan {
		http.Error(w, "stop_after_state must be one of: "+strings.Join(stateNames()[Plan:], ", "), http.StatusBadRequest)
		return
	}

	if err := validateCtxPatch(req.CtxPatch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	rec, err := LoadRunRecord(dir)
	if err != nil {
		http.Error(w, "load run.json: "+err.Error(), http.StatusConflict)
		return
	}
	srcCtx, hasCtx := readCtxFile(dir)
	if !hasCtx {
		http.Error(w, "ctx.json not found for run", http.StatusConflict)
		return
	}

	// Verify manifest and tree hashes when present/expected.
	var manifestHash string
	if m, merr := loadPromptManifest(dir); merr == nil {
		manifestHash = m.ManifestHash
		if req.ExpectedManifestHash != "" && m.ManifestHash != req.ExpectedManifestHash {
			http.Error(w, fmt.Sprintf("stale manifest hash: got %s, want %s", m.ManifestHash, req.ExpectedManifestHash), http.StatusConflict)
			return
		}
	} else if req.ExpectedManifestHash != "" {
		http.Error(w, "manifest.json missing or invalid: "+merr.Error(), http.StatusConflict)
		return
	}
	if req.ExpectedTreeHash != "" && rec.CandidateTree != req.ExpectedTreeHash {
		http.Error(w, fmt.Sprintf("stale tree hash: got %s, want %s", rec.CandidateTree, req.ExpectedTreeHash), http.StatusConflict)
		return
	}

	patchedCtx := *srcCtx
	if err := applyCtxPatch(&patchedCtx, req.CtxPatch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := applyReplayBudgetPolicy(&patchedCtx, req.BudgetPolicy, req.BudgetExtend); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	step := steps[startState]
	dryRun := false
	if req.DryRun != nil {
		dryRun = *req.DryRun
	} else if step.Effects.Has(EffectAgent) || step.Effects.Has(EffectWorkspace) || step.Effects.Has(EffectTrackerPublish) {
		// Default side-effectful/agent replays to dry-run preview.
		dryRun = true
	}

	if dryRun {
		resp := map[string]any{
			"api":              apiVersion,
			"dry_run":          true,
			"replay_of":        id.String(),
			"start_state":      step.Name,
			"stop_after_state": stopState.String(),
			"effects":          step.Effects.String(),
			"budget_policy":    req.BudgetPolicy,
			"manifest_hash":    manifestHash,
			"candidate_tree":   rec.CandidateTree,
			"patched_ctx":      projectCtx(&patchedCtx),
		}
		if step.Role != "" {
			prof := baseProfile
			if p, perr := loadRunProfile(dir); perr == nil {
				prof = p
			}
			notes, _, _ := readNotesDir(prof.NotesDir, nil)
			if tree, cerr := compilePrompt(PromptInput{
				State:     startState,
				Step:      step,
				Profile:   prof,
				Notes:     notesForRole(notes, step.Role),
				Preamble:  "Dry-run preview for " + step.Name,
				Untrusted: untrustedSlotsFromCtx(&patchedCtx),
			}); cerr == nil {
				resp["prompt_preview"] = map[string]any{
					"system": tree.System,
					"user":   tree.User,
					"schema": tree.Schema,
					"hash":   sha256Hex([]byte(tree.System + "\x00" + tree.User)),
				}
			}
		}
		appendAuditEvent(root, map[string]any{
			"event":            "replay-dry-run",
			"replay_of":        id.String(),
			"start_state":      step.Name,
			"stop_after_state": stopState.String(),
			"remote_addr":      r.RemoteAddr,
		})
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Write/publish steps require explicit confirmation and an idempotency key.
	if step.Effects.Has(EffectWorkspace) || step.Effects.Has(EffectTrackerPublish) {
		if !req.Confirm {
			http.Error(w, "explicit confirmation (confirm=true) required for workspace/publish replay", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.IdempotencyKey) == "" {
			http.Error(w, "idempotency_key required for workspace/publish replay", http.StatusBadRequest)
			return
		}
	}

	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		now := time.Now()
		replayIdempotencyMu.Lock()
		if prev, exists := replayIdempotencyCache[key]; exists {
			if prev.CreatedAt.IsZero() || now.Sub(prev.CreatedAt) > replayIdempotencyTTL {
				delete(replayIdempotencyCache, key)
			} else {
				replayIdempotencyMu.Unlock()
				if prev.ReplayOf != id.String() || prev.StartState != step.Name || prev.StopAfter != stopState.String() {
					http.Error(w, "idempotency_key already used for a different replay request", http.StatusConflict)
					return
				}
				writeJSON(w, prev.Status, prev.Body)
				return
			}
		}
		replayIdempotencyMu.Unlock()
	}

	roots := allowedRoots
	if len(roots) == 0 {
		roots = configuredRoots(baseProfile, id.Repo)
	}
	worktree := req.Worktree
	if worktree != "" {
		canonicalWT, werr := allowedRepo(worktree, roots)
		if werr != nil {
			http.Error(w, "worktree rejected: "+werr.Error(), http.StatusForbidden)
			return
		}
		worktree = canonicalWT
	} else {
		worktree = srcCtx.Repo
		if len(allowedRoots) > 0 && worktree != "" {
			if _, werr := resolveAllowedPath(worktree, roots); werr != nil {
				http.Error(w, "worktree rejected: "+werr.Error(), http.StatusForbidden)
				return
			}
		}
	}

	if runnerFor == nil {
		http.Error(w, "runner unavailable", http.StatusServiceUnavailable)
		return
	}
	runner, err := runnerFor(id.Repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	job := Job{
		Issue:                id.Issue,
		IssueRef:             id.EffectiveIssueRef(),
		Repo:                 id.Repo,
		Worktree:             worktree,
		Branch:               rec.Branch,
		PR:                   rec.PR,
		StartState:           step.Name,
		StopAfterState:       stopState.String(),
		ReplayOf:             id.String(),
		BudgetPolicy:         req.BudgetPolicy,
		BudgetExtend:         req.BudgetExtend,
		CtxPatch:             req.CtxPatch,
		Confirm:              req.Confirm,
		IdempotencyKey:       strings.TrimSpace(req.IdempotencyKey),
		ExpectedManifestHash: req.ExpectedManifestHash,
		ExpectedTreeHash:     req.ExpectedTreeHash,
	}
	if !runner.EnqueueReplayIfUnlocked(job, id.Repo, id.Issue, worktree, rec.PR, id.String()) {
		http.Error(w, "worktree, issue, or PR is already locked by an active run", http.StatusConflict)
		return
	}

	resp := map[string]any{
		"api":              apiVersion,
		"accepted":         true,
		"dry_run":          false,
		"replay_of":        id.String(),
		"start_state":      step.Name,
		"stop_after_state": stopState.String(),
		"effects":          step.Effects.String(),
		"budget_policy":    req.BudgetPolicy,
		"worktree":         worktree,
	}
	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		now := time.Now()
		replayIdempotencyMu.Lock()
		pruneReplayIdempotencyLocked(now)
		replayIdempotencyCache[key] = replayIdempotencyEntry{
			ReplayOf:   id.String(),
			StartState: step.Name,
			StopAfter:  stopState.String(),
			Status:     http.StatusAccepted,
			Body:       resp,
			CreatedAt:  now,
		}
		replayIdempotencyMu.Unlock()
	}
	appendAuditEvent(root, map[string]any{
		"event":            "replay-enqueued",
		"replay_of":        id.String(),
		"start_state":      step.Name,
		"stop_after_state": stopState.String(),
		"effects":          step.Effects.String(),
		"idempotency_key":  strings.TrimSpace(req.IdempotencyKey),
		"remote_addr":      r.RemoteAddr,
	})
	writeJSON(w, http.StatusAccepted, resp)
}

func untrustedSlotsFromCtx(c *Ctx) map[string]string {
	if c == nil {
		return nil
	}
	slots := map[string]string{}
	if c.Body != "" {
		slots["issue"] = c.Body
	}
	if c.Comments != "" {
		slots["comments"] = c.Comments
	}
	if c.Evidence != "" {
		slots["evidence"] = c.Evidence
	}
	if c.Feedback != "" {
		slots["feedback"] = c.Feedback
	}
	if c.CheckOut != "" {
		slots["check"] = c.CheckOut
	}
	if c.Diff != "" {
		slots["diff"] = c.Diff
	}
	if c.Summary != "" {
		slots["summary"] = c.Summary
	}
	if c.Verdict != "" {
		slots["verdict"] = c.Verdict
	}
	if c.Handoff != "" {
		slots["handoff"] = c.Handoff
	}
	return slots
}
