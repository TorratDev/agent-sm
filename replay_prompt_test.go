package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStepEffectsClassified(t *testing.T) {
	for s := State(0); s < numSteps; s++ {
		if steps[s].Effects == 0 {
			t.Fatalf("step %s (%d) has zero Effects", steps[s].Name, s)
		}
	}
	if steps[Check].Effects != EffectReadOnly {
		t.Fatalf("Check effects = %s, want ReadOnly", steps[Check].Effects)
	}
	if steps[Plan].Effects != EffectAgent || steps[Review].Effects != EffectAgent || steps[Investigate].Effects != EffectAgent {
		t.Fatalf("agent-only steps misclassified: plan=%s review=%s investigate=%s",
			steps[Plan].Effects, steps[Review].Effects, steps[Investigate].Effects)
	}
	if steps[Execute].Effects != (EffectAgent|EffectWorkspace) || steps[Resolve].Effects != (EffectAgent|EffectWorkspace) {
		t.Fatalf("workspace agent steps misclassified: execute=%s resolve=%s",
			steps[Execute].Effects, steps[Resolve].Effects)
	}
	if steps[Publish].Effects != (EffectWorkspace | EffectTrackerPublish) {
		t.Fatalf("Publish effects = %s, want Workspace|TrackerPublish", steps[Publish].Effects)
	}
}

func TestSingleNodeReplayStopsAfterOneNode(t *testing.T) {
	dir := t.TempDir()
	r := testRun(t, defaultProfile("pi"), &Ctx{Repo: dir, Scratch: dir, Issue: 42}, "")
	r.HasStopAfter = true
	r.StopAfter = Execute

	var ran []string
	r.Steps = fake(t, map[State]func(*Run) Out{
		Execute: func(*Run) Out { ran = append(ran, "execute"); return Ok },
		Check:   func(*Run) Out { ran = append(ran, "check"); return Pass },
		Review:  func(*Run) Out { ran = append(ran, "review"); return Pass },
		Publish: func(*Run) Out { ran = append(ran, "publish"); return Ok },
	})

	exit := run(r, Execute)
	if exit != Ready {
		t.Fatalf("single-node replay exit = %v, want %v", exit, Ready)
	}
	if len(ran) != 1 || ran[0] != "execute" {
		t.Fatalf("single-node replay ran %v, want [execute] only", ran)
	}
}

func TestReplayCtxPatchAllowlist(t *testing.T) {
	okPatch := map[string]any{
		"Feedback":     "fix the nil check",
		"Objective":    "updated objective",
		"Points":       []any{"point 1", "point 2"},
		"Verification": "go test ./...",
		"Evidence":     "observed panic at line 10",
	}
	c := &Ctx{}
	if err := applyCtxPatch(c, okPatch); err != nil {
		t.Fatalf("allowlisted patch rejected: %v", err)
	}
	if c.Feedback != "fix the nil check" || len(c.Points) != 2 || c.Evidence != "observed panic at line 10" {
		t.Fatalf("allowlisted patch not applied: %+v", c)
	}

	forbidden := []string{
		"Repo", "Scratch", "Base", "Branch", "Level",
		"Files", "RunBudget", "Cost", "Proposal", "rejected",
	}
	for _, field := range forbidden {
		err := validateCtxPatch(map[string]any{field: "evil"})
		if err == nil {
			t.Fatalf("forbidden Ctx field %q was allowed", field)
		}
	}
}

func TestReplayDryRunDefaultConfirmationAndStaleHashes(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	id := RunID{Repo: repo, Issue: 17, Attempt: 1}
	dir := setupTestRunDir(t, root, id, nil, "gave-up")

	c := &Ctx{Repo: repo, Scratch: dir, Issue: 17, Branch: "sm/issue-17-1", Body: "issue body"}
	if err := saveCtxAtomic(dir, c); err != nil {
		t.Fatal(err)
	}
	rec, err := LoadRunRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec.Branch = "sm/issue-17-1"
	rec.CandidateTree = "tree-abc"
	rec.PR = "99"
	if err := SaveRunRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	r := testRun(t, defaultProfile("pi"), c, "")
	r.ID = id
	r.scratchDir = dir
	m, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatal(err)
	}

	notesDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notesDir, "planner.md"), []byte("FROZEN_PLANNER_NOTE_XYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	prof := defaultProfile("pi")
	prof.NotesDir = notesDir
	if err := saveRunProfile(dir, prof); err != nil {
		t.Fatal(err)
	}

	runner := &Runner{repo: repo, slots: newSlots(1)}
	mux := http.NewServeMux()
	allowed := normalizeRoots([]string{repo})
	registerRunAPI(mux, root, nil, prof, allowed, func(string) (*Runner, error) { return runner, nil }, func(*http.Request) bool { return true })

	postReplay := func(payload map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/runs/"+id.String()+"/replay", bytes.NewReader(b))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// 1. Forbidden Ctx field rejected.
	if w := postReplay(map[string]any{
		"start_state": "plan",
		"ctx_patch":   map[string]any{"RunBudget": 9999.0},
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("forbidden ctx_patch status = %d, want 400: %s", w.Code, w.Body.String())
	}

	// 2. Stale manifest hash rejected.
	if w := postReplay(map[string]any{
		"start_state":            "plan",
		"expected_manifest_hash": "0000stale",
	}); w.Code != http.StatusConflict {
		t.Fatalf("stale manifest hash status = %d, want 409: %s", w.Code, w.Body.String())
	}

	// 3. Stale tree hash rejected.
	if w := postReplay(map[string]any{
		"start_state":        "execute",
		"expected_tree_hash": "tree-stale",
	}); w.Code != http.StatusConflict {
		t.Fatalf("stale tree hash status = %d, want 409: %s", w.Code, w.Body.String())
	}

	// 4. Default dry-run preview for agent/workspace steps includes frozen Notes.
	w := postReplay(map[string]any{
		"start_state":            "plan",
		"expected_manifest_hash": m.ManifestHash,
		"expected_tree_hash":     "tree-abc",
		"ctx_patch":              map[string]any{"Feedback": "focus on tests"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("dry-run replay status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var dryResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &dryResp); err != nil {
		t.Fatal(err)
	}
	if dryResp["dry_run"] != true || dryResp["stop_after_state"] != "plan" {
		t.Fatalf("unexpected dry-run response: %+v", dryResp)
	}
	preview, ok := dryResp["prompt_preview"].(map[string]any)
	if !ok {
		t.Fatalf("expected prompt_preview in dry-run response")
	}
	if usr, _ := preview["user"].(string); !strings.Contains(usr, "FROZEN_PLANNER_NOTE_XYZ") {
		t.Fatalf("expected frozen planner notes in prompt_preview.user, got: %s", usr)
	}

	// 5. Write/publish step with dry_run=false requires confirm=true and idempotency_key.
	dryFalse := false
	if w := postReplay(map[string]any{
		"start_state": "execute",
		"dry_run":     dryFalse,
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("missing confirm status = %d, want 400", w.Code)
	}
	if w := postReplay(map[string]any{
		"start_state": "execute",
		"dry_run":     dryFalse,
		"confirm":     true,
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("missing idempotency_key status = %d, want 400", w.Code)
	}

	// 6. Worktree outside allowedRoots is rejected with 403 Forbidden.
	outsideWT := t.TempDir()
	testGit(t, outsideWT, "init", "-q", "-b", "main")
	if w := postReplay(map[string]any{
		"start_state":     "execute",
		"dry_run":         dryFalse,
		"confirm":         true,
		"idempotency_key": "outside-wt-1",
		"worktree":        outsideWT,
	}); w.Code != http.StatusForbidden {
		t.Fatalf("outside worktree status = %d, want 403: %s", w.Code, w.Body.String())
	}
}

func TestReplayPreventsConcurrentWorktreeLock(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	id := RunID{Repo: repo, Issue: 21, Attempt: 1}
	dir := setupTestRunDir(t, root, id, nil, "gave-up")

	wtRoot := t.TempDir()
	wt := filepath.Join(wtRoot, "21-sm-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Ctx{Repo: wt, Scratch: dir, Issue: 21, Branch: "sm/issue-21-1"}
	if err := saveCtxAtomic(dir, c); err != nil {
		t.Fatal(err)
	}
	rec, err := LoadRunRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec.Branch = "sm/issue-21-1"
	rec.PR = "121"
	if err := SaveRunRecord(dir, rec); err != nil {
		t.Fatal(err)
	}

	blockCh := make(chan struct{})
	defer close(blockCh)
	runner := &Runner{
		repo:  repo,
		slots: newSlots(2),
		run:   func(*Job) { <-blockCh },
	}
	runner.Enqueue([]Job{{Issue: 21, Repo: repo, Worktree: wt, PR: "121"}})

	mux := http.NewServeMux()
	allowed := normalizeRoots([]string{repo, wtRoot})
	registerRunAPI(mux, root, nil, defaultProfile("pi"), allowed, func(string) (*Runner, error) { return runner, nil }, func(*http.Request) bool { return true })

	b, _ := json.Marshal(map[string]any{
		"start_state":     "execute",
		"dry_run":         false,
		"confirm":         true,
		"idempotency_key": "lock-test-1",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/runs/"+id.String()+"/replay", bytes.NewReader(b))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("concurrent worktree replay status = %d, want 409: %s", w.Code, w.Body.String())
	}

	// Verify EnqueueReplayIfUnlocked directly rejects conflicting jobs and accepts non-conflicting ones.
	if runner.EnqueueReplayIfUnlocked(Job{Issue: 21, Repo: repo, Worktree: wt}, repo, 21, wt, "121", id.String()) {
		t.Fatal("EnqueueReplayIfUnlocked accepted conflicting job")
	}
}

func TestReplayIdempotencyPruning(t *testing.T) {
	replayIdempotencyMu.Lock()
	orig := replayIdempotencyCache
	replayIdempotencyCache = map[string]replayIdempotencyEntry{}
	defer func() {
		replayIdempotencyCache = orig
		replayIdempotencyMu.Unlock()
	}()

	now := time.Now()
	replayIdempotencyCache["expired"] = replayIdempotencyEntry{CreatedAt: now.Add(-25 * time.Hour)}
	for i := 0; i < replayIdempotencyMaxEntries+5; i++ {
		replayIdempotencyCache[fmt.Sprintf("k-%d", i)] = replayIdempotencyEntry{CreatedAt: now.Add(time.Duration(i) * time.Millisecond)}
	}
	pruneReplayIdempotencyLocked(now)
	if _, exists := replayIdempotencyCache["expired"]; exists {
		t.Fatal("expired entry was not pruned")
	}
	if len(replayIdempotencyCache) >= replayIdempotencyMaxEntries {
		t.Fatalf("expected < %d entries after prune, got %d", replayIdempotencyMaxEntries, len(replayIdempotencyCache))
	}
	if _, exists := replayIdempotencyCache["k-0"]; exists {
		t.Fatal("oldest entry was not evicted")
	}
}

func TestResumeHardenedBranchTreeAndManifestValidation(t *testing.T) {
	wt := t.TempDir()
	testGit(t, wt, "init")
	testGit(t, wt, "config", "user.email", "test@example.com")
	testGit(t, wt, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, wt, "add", "a.txt")
	testGit(t, wt, "commit", "-m", "init")
	testGit(t, wt, "checkout", "-b", "sm/issue-33-2")
	treeHash := testGit(t, wt, "rev-parse", "HEAD^{tree}")

	scratch := t.TempDir()
	id := RunID{Repo: canonicalMainRepo(wt), Issue: 33, Attempt: 2}
	c := &Ctx{Repo: wt, Scratch: scratch, Issue: 33, Branch: "sm/issue-33-2"}
	if err := saveCtxAtomic(scratch, c); err != nil {
		t.Fatal(err)
	}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Repo:          id.Repo,
		Issue:         33,
		Attempt:       2,
		Branch:        "sm/issue-33-2",
		CandidateTree: treeHash,
		Rounds:        2,
		Visits:        map[string]int{"execute": 2},
	}
	if err := SaveRunRecord(scratch, rec); err != nil {
		t.Fatal(err)
	}

	r := testRun(t, defaultProfile("pi"), &Ctx{Repo: wt, Scratch: scratch, Issue: 33, Branch: "sm/issue-33-2"}, "")
	r.ID = id
	r.scratchDir = scratch
	m, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatal(err)
	}

	// Valid resume on sm/issue-33-2 restores Visits and Rounds.
	r.ExpectedManifestHash = m.ManifestHash
	r.ExpectedTreeHash = treeHash
	st, err := resume(r, "execute")
	if err != nil || st != Execute {
		t.Fatalf("resume on sm/issue-33-2 failed: %v, %v", st, err)
	}
	if r.Visits[Execute] != 2 || r.Rounds != 2 {
		t.Fatalf("restored Visits[Execute]=%d Rounds=%d, want 2/2", r.Visits[Execute], r.Rounds)
	}

	// Stale manifest hash rejected.
	r.ExpectedManifestHash = "stale-manifest"
	if _, err := resume(r, "execute"); err == nil {
		t.Fatal("expected stale manifest hash error")
	}
	r.ExpectedManifestHash = m.ManifestHash

	// Stale tree hash rejected.
	r.ExpectedTreeHash = "stale-tree"
	if _, err := resume(r, "execute"); err == nil {
		t.Fatal("expected stale tree hash error")
	}
	r.ExpectedTreeHash = treeHash

	// Wrong branch rejected.
	testGit(t, wt, "checkout", "-b", "other-branch")
	if _, err := resume(r, "execute"); err == nil {
		t.Fatal("expected branch mismatch error")
	}
}

func TestPromptTreeAPIsAuthIfMatchAndAudit(t *testing.T) {
	root := t.TempDir()
	overlayDir := t.TempDir()
	prof := defaultProfile("pi")
	prof.PromptsDir = overlayDir

	authed := false
	mux := http.NewServeMux()
	registerPromptAPI(mux, root, prof, func(*http.Request) bool { return authed })

	// Unauthenticated requests are rejected.
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/api/prompts"},
		{http.MethodGet, "/api/prompts/plan"},
		{http.MethodPut, "/api/prompts/plan"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("unauthenticated %s %s = %d, want 403", tc.method, tc.path, w.Code)
		}
	}

	authed = true

	// GET /api/prompts lists branches.
	listReq := httptest.NewRequest(http.MethodGet, "/api/prompts", nil)
	listW := httptest.NewRecorder()
	mux.ServeHTTP(listW, listReq)
	if listW.Code != http.StatusOK {
		t.Fatalf("GET /api/prompts = %d, want 200", listW.Code)
	}

	// GET /api/prompts/plan returns resolved preview and ETag.
	getReq := httptest.NewRequest(http.MethodGet, "/api/prompts/plan", nil)
	getW := httptest.NewRecorder()
	mux.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET /api/prompts/plan = %d, want 200", getW.Code)
	}
	var planDoc struct {
		Hash     string         `json:"hash"`
		Overlaid bool           `json:"overlaid"`
		Resolved map[string]any `json:"resolved"`
	}
	if err := json.Unmarshal(getW.Body.Bytes(), &planDoc); err != nil {
		t.Fatal(err)
	}
	if planDoc.Hash == "" || planDoc.Overlaid || planDoc.Resolved["system"] == "" {
		t.Fatalf("unexpected GET /api/prompts/plan payload: %+v", planDoc)
	}

	putPlan := func(ifMatch string, body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/prompts/plan", bytes.NewReader(b))
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// Missing If-Match -> 428.
	if w := putPlan("", map[string]any{"content": "updated planner"}); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match = %d, want 428", w.Code)
	}

	// Stale If-Match -> 412.
	if w := putPlan(`"deadbeef"`, map[string]any{"content": "updated planner"}); w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match = %d, want 412", w.Code)
	}

	// Delimiter spoofing / empty content rejected -> 400.
	if w := putPlan(planDoc.Hash, map[string]any{"content": "--- untrusted slot: issue (cap 10) ---"}); w.Code != http.StatusBadRequest {
		t.Fatalf("spoofed delimiter = %d, want 400", w.Code)
	}
	if w := putPlan(planDoc.Hash, map[string]any{"content": "   "}); w.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt = %d, want 400", w.Code)
	}

	// Valid PUT with If-Match writes atomically to overlay dir and emits audit event.
	origRole := steps[Plan].Role
	w := putPlan(`"`+planDoc.Hash+`"`, map[string]any{
		"content":        "Operator-edited planner prompt.",
		"required_slots": []string{"issue"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("valid PUT /api/prompts/plan = %d, want 200: %s", w.Code, w.Body.String())
	}
	if steps[Plan].Role != origRole {
		t.Fatalf("global steps[Plan].Role mutated")
	}
	overlayBytes, err := os.ReadFile(filepath.Join(overlayDir, "generic", "planner.md"))
	if err != nil || string(overlayBytes) != "Operator-edited planner prompt." {
		t.Fatalf("overlay file mismatch: err=%v content=%q", err, string(overlayBytes))
	}
	auditBytes, err := os.ReadFile(filepath.Join(root, "audit.jsonl"))
	if err != nil || !strings.Contains(string(auditBytes), `"event":"prompt-updated"`) {
		t.Fatalf("audit.jsonl missing prompt-updated event: err=%v content=%q", err, string(auditBytes))
	}
}
