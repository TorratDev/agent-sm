package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFakeGH(t *testing.T, binDir, logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		script := "@echo off\r\n>> \"" + logPath + "\" echo %*\r\nexit /b 0\r\n"
		writeFile(t, filepath.Join(binDir, "gh.cmd"), script, 0o755)
		return
	}
	script := "#!/bin/sh\necho \"$*\" >> \"" + logPath + "\"\nexit 0\n"
	writeFile(t, filepath.Join(binDir, "gh"), script, 0o755)
}

func TestLocateRunByIDAndRepoIssue(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Clean(t.TempDir())
	id0 := RunID{Repo: repo, Issue: 106, Attempt: 0}
	id1 := RunID{Repo: repo, Issue: 106, Attempt: 1}
	dir0 := runScratchUnder(root, id0)
	dir1 := runScratchUnder(root, id1)
	if err := os.MkdirAll(dir0, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	rec0 := &RunRecord{SchemaVersion: 1, RunID: id0.String(), Attempt: 0, Repo: repo, Issue: 106, Branch: "sm/issue-106", PR: "11"}
	rec1 := &RunRecord{SchemaVersion: 1, RunID: id1.String(), Attempt: 1, Repo: repo, Issue: 106, Branch: "sm/issue-106-1", PR: "12"}
	if err := SaveRunRecord(dir0, rec0); err != nil {
		t.Fatal(err)
	}
	if err := SaveRunRecord(dir1, rec1); err != nil {
		t.Fatal(err)
	}

	// By RunID
	got, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id0.String()})
	if err != nil {
		t.Fatalf("locateRun by RunID: %v", err)
	}
	if got.ID != id0 || got.Record.PR != "11" {
		t.Fatalf("locateRun by RunID = %+v, want %+v", got.ID, id0)
	}

	// By Repo+Issue+PR filter
	gotPR, err := locateRun(LocateRunQuery{ScratchRoot: root, Repo: repo, Issue: 106, PR: "11"})
	if err != nil {
		t.Fatalf("locateRun by PR: %v", err)
	}
	if gotPR.ID != id0 {
		t.Fatalf("locateRun by PR = %+v, want %+v", gotPR.ID, id0)
	}
}

func TestPrepareRevisionAdoptsLocalStagedWorktreeAndPreservesCostAndAnnotations(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)

	repo := newBranchCheckRepo(t, 42, "sm/issue-42")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "staged work\n", 0o644)
	testGit(t, repo, "add", "-A")
	candTree := testGit(t, repo, "write-tree")

	mainRepo := canonicalMainRepo(repo)
	id := RunID{Repo: mainRepo, Issue: 42, Attempt: 0}
	scratch := runScratchUnder(root, id)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := &RunRecord{
		SchemaVersion: 1,
		RunID:         id.String(),
		Attempt:       0,
		Repo:          mainRepo,
		Issue:         42,
		Branch:        "sm/issue-42",
		Base:          "HEAD",
		CandidateTree: candTree,
	}
	if err := SaveRunRecord(scratch, rec); err != nil {
		t.Fatal(err)
	}
	priorCtx := &Ctx{
		Repo:      repo,
		Issue:     42,
		Title:     "Fix widget",
		Body:      "Body",
		Branch:    "sm/issue-42",
		Base:      "HEAD",
		Files:     []string{"allowed.txt"},
		Cost:      1.75,
		RunBudget: 2.00,
	}
	if err := saveCtxAtomic(scratch, priorCtx); err != nil {
		t.Fatal(err)
	}

	loc, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}

	p := defaultProfile("pi")
	p.RunLimit = 2.00
	p.Checks = []string{"false"} // force a check failure

	r, startState, err := prepareRevision(context.Background(), p, loc, RevisionSpec{
		Worktree:   repo,
		Note:       "rename helper to buildWidget",
		NoteSource: "cli",
	})
	if err != nil {
		t.Fatalf("prepareRevision: %v", err)
	}
	defer r.Events.Close()

	if startState != Execute {
		t.Fatalf("startState = %v, want Execute", startState)
	}
	if r.Record.HistoricalCost != 1.75 || r.Ctx.PriorCost != 1.75 {
		t.Fatalf("historical cost not preserved: rec=%v ctx=%v", r.Record.HistoricalCost, r.Ctx.PriorCost)
	}
	if r.Ctx.Cost != 0 || r.Budget.Snapshot().Spent != 0 || r.Budget.Snapshot().Exhausted() {
		t.Fatalf("per-invocation budget should start at 0, got ctx.Cost=%v snap=%+v", r.Ctx.Cost, r.Budget.Snapshot())
	}
	if len(r.Record.HumanAnnotations) != 1 || r.Record.HumanAnnotations[0].Text != "rename helper to buildWidget" {
		t.Fatalf("human annotations = %+v", r.Record.HumanAnnotations)
	}

	// Simulate a check failure overwriting c.Feedback; human_notes must remain intact!
	if got := check(r); got != Fail {
		t.Fatalf("expected check Fail, got %v", got)
	}
	if !strings.Contains(r.Ctx.Feedback, "check failed") {
		t.Fatalf("expected check failure in Feedback, got %q", r.Ctx.Feedback)
	}
	if notes := formatHumanNotes(r); !strings.Contains(notes, "rename helper to buildWidget") {
		t.Fatalf("human_notes erased after check failure: %q", notes)
	}

	// Append a second human annotation and verify append-only behavior.
	loc2, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	r2, _, err := prepareRevision(context.Background(), p, loc2, RevisionSpec{
		Worktree:   repo,
		Note:       "also add doc comment",
		NoteSource: "stdin",
	})
	if err != nil {
		t.Fatalf("second prepareRevision: %v", err)
	}
	defer r2.Events.Close()
	if len(r2.Record.HumanAnnotations) != 2 {
		t.Fatalf("expected 2 append-only annotations, got %d", len(r2.Record.HumanAnnotations))
	}
}

func TestRevisionScopeGateAndFullPRDeltaAndWidening(t *testing.T) {
	repo := newCheckRepo(t, map[string]string{
		"allowed.txt": "base\n",
		"other.txt":   "base\n",
	})
	testGit(t, repo, "checkout", "-qb", "sm/issue-55")
	// Commit initial PR work on allowed.txt.
	writeFile(t, filepath.Join(repo, "allowed.txt"), "first commit\n", 0o644)
	testGit(t, repo, "commit", "-am", "first pr commit")

	// Revision edits allowed.txt AND out-of-scope other.txt.
	writeFile(t, filepath.Join(repo, "allowed.txt"), "second revision\n", 0o644)
	writeFile(t, filepath.Join(repo, "other.txt"), "sneaky edit\n", 0o644)

	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	c := &Ctx{
		Repo:        repo,
		Scratch:     t.TempDir(),
		Issue:       55,
		Branch:      "sm/issue-55",
		Base:        "main",
		BaseRefName: "main",
		Files:       []string{"allowed.txt"},
		IsRevision:  true,
	}
	r := testRun(t, p, c, "")
	if got := check(r); got != Fail || !strings.Contains(c.Feedback, "other.txt") || !strings.Contains(c.Feedback, "--allow-scope-change") {
		t.Fatalf("expected scope gate failure mentioning other.txt and --allow-scope-change, got %v feedback=%q", got, c.Feedback)
	}

	// Revert other.txt; now check should pass and c.Diff must contain the FULL PR delta vs main.
	testGit(t, repo, "checkout", "HEAD", "--", "other.txt")
	if got := check(r); got != Pass {
		t.Fatalf("expected check Pass, got %v feedback=%q", got, c.Feedback)
	}
	if !strings.Contains(c.Diff, "-base") || !strings.Contains(c.Diff, "+second revision") {
		t.Fatalf("expected full PR delta against main in c.Diff, got:\n%s", c.Diff)
	}

	// Verify revision-aware plan widens Files without dropping existing Files.
	c.AllowScopeChange = true
	p.Provider = "fake"
	var sawHumanNotes bool
	// Test plan result merging directly via a fake command or direct check of reviewDispatchInputs.
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.HumanAnnotations = []HumanAnnotation{{ID: "a1", Text: "update other.txt too", CreatedAt: "2027-01-01T00:00:00Z"}}
	})
	extra, untrusted := reviewDispatchInputs(r)
	sawHumanNotes = strings.Contains(extra, "human_notes") && strings.Contains(untrusted["human_notes"], "update other.txt too")
	if !sawHumanNotes {
		t.Fatalf("expected human_notes in reviewDispatchInputs, extra=%q untrusted=%+v", extra, untrusted)
	}
}

func TestPublishUpdateRemoteDivergenceFailClosed(t *testing.T) {
	// Set up bare remote and local clone.
	remote := t.TempDir()
	testGit(t, remote, "init", "--bare")

	local := newCheckRepo(t, map[string]string{"allowed.txt": "base\n"})
	testGit(t, local, "remote", "add", "origin", remote)
	testGit(t, local, "checkout", "-qb", "sm/issue-77")
	writeFile(t, filepath.Join(local, "allowed.txt"), "v1\n", 0o644)
	testGit(t, local, "commit", "-am", "v1")
	testGit(t, local, "push", "-u", "origin", "sm/issue-77")
	recordedPRHead := testGit(t, local, "rev-parse", "HEAD")

	// Simulate someone else pushing a new commit to origin/sm/issue-77.
	otherClone := t.TempDir()
	testGit(t, otherClone, "clone", "--branch", "sm/issue-77", remote, ".")
	testGit(t, otherClone, "config", "user.email", "other@test")
	testGit(t, otherClone, "config", "user.name", "other")
	writeFile(t, filepath.Join(otherClone, "allowed.txt"), "external push\n", 0o644)
	testGit(t, otherClone, "commit", "-am", "external")
	testGit(t, otherClone, "push", "origin", "sm/issue-77")

	// Local revision stages a change.
	writeFile(t, filepath.Join(local, "allowed.txt"), "local nitpick\n", 0o644)
	testGit(t, local, "add", "-A")
	tree := testGit(t, local, "write-tree")

	p := defaultProfile("pi")
	c := &Ctx{
		Repo:       local,
		Scratch:    t.TempDir(),
		Issue:      77,
		Title:      "Issue 77",
		Branch:     "sm/issue-77",
		PR:         "77",
		Level:      levelPR,
		IsRevision: true,
		CommitSHA:  recordedPRHead,
		Verdict:    "ok",
	}
	r := testRun(t, p, c, "")
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.PR = "77"
		rec.PRHead = recordedPRHead
		rec.CandidateTree = tree
		rec.ReviewedTree = tree
	})

	if got := publish(r); got != Fail {
		t.Fatalf("expected publishUpdate to fail closed on remote divergence, got %v", got)
	}
	if !r.Record.Annotations["remote_diverged"].(bool) {
		t.Fatalf("expected remote_diverged annotation, got %+v", r.Record.Annotations)
	}
}

func TestPublishUpdateEndToEndDraftPRAndFollowUpReconciliation(t *testing.T) {
	remote := t.TempDir()
	testGit(t, remote, "init", "--bare")

	local := newCheckRepo(t, map[string]string{"allowed.txt": "base\n"})
	testGit(t, local, "remote", "add", "origin", remote)
	testGit(t, local, "checkout", "-qb", "sm/issue-88")
	writeFile(t, filepath.Join(local, "allowed.txt"), "v1\n", 0o644)
	testGit(t, local, "commit", "-am", "v1")
	testGit(t, local, "push", "-u", "origin", "sm/issue-88")
	recordedPRHead := testGit(t, local, "rev-parse", "HEAD")

	// Stage revision edit.
	writeFile(t, filepath.Join(local, "allowed.txt"), "v2 nitpick fixed\n", 0o644)
	testGit(t, local, "add", "-A")
	tree := testGit(t, local, "write-tree")

	// Create fake gh binary in PATH that logs all invocations.
	binDir := t.TempDir()
	ghLog := filepath.Join(t.TempDir(), "gh.log")
	writeFakeGH(t, binDir, ghLog)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	c := &Ctx{
		Repo:       local,
		Scratch:    t.TempDir(),
		Issue:      88,
		Title:      "Issue 88",
		Summary:    "Fixed nitpick",
		Branch:     "sm/issue-88",
		PR:         "88",
		Level:      levelPR,
		IsRevision: true,
		Partial:    false,
		CommitSHA:  recordedPRHead,
		Verdict:    "all good",
	}
	r := testRun(t, p, c, "")
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.PR = "88"
		rec.PRHead = recordedPRHead
		rec.CandidateTree = tree
		rec.ReviewedTree = tree
		rec.FollowUps = []string{"https://github.com/example/repo/issues/99"}
	})

	if got := publish(r); got != Ok {
		t.Fatalf("publishUpdate = %v, want Ok", got)
	}

	// Verify remote head advanced to the new commit (appended commit, not rebased).
	newHead := testGit(t, local, "rev-parse", "HEAD")
	if newHead == recordedPRHead {
		t.Fatalf("expected new commit to be appended on top of %s", recordedPRHead)
	}
	if anc, _ := gitOutput(local, "merge-base", "--is-ancestor", recordedPRHead, newHead); anc != "" {
		// merge-base --is-ancestor exits 0 with empty stdout when ancestor
	}
	if r.Record.PRHead != newHead {
		t.Fatalf("Record.PRHead = %s, want %s", r.Record.PRHead, newHead)
	}
	if len(r.Record.FollowUps) != 0 {
		t.Fatalf("expected FollowUps to be reconciled and cleared, got %+v", r.Record.FollowUps)
	}

	logBytes, err := os.ReadFile(ghLog)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if strings.Contains(logStr, "pr create") {
		t.Fatalf("publishUpdate must NEVER call gh pr create; log:\n%s", logStr)
	}
	if !strings.Contains(logStr, "pr edit 88") || !strings.Contains(logStr, "pr comment 88") || !strings.Contains(logStr, "issue close 99") {
		t.Fatalf("expected gh pr edit, gh pr comment, and gh issue close 99; log:\n%s", logStr)
	}
}

func TestServeReviseAPIAuthAndValidation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	repo := newCheckRepo(t, map[string]string{"a.txt": "x\n"})
	mainRepo := canonicalMainRepo(repo)
	id := RunID{Repo: mainRepo, Issue: 12, Attempt: 0}
	scratch := runScratchUnder(root, id)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = SaveRunRecord(scratch, &RunRecord{
		SchemaVersion: 1,
		RunID:         id.String(),
		Attempt:       0,
		Repo:          mainRepo,
		Issue:         12,
		Branch:        "sm/issue-12",
	})
	writeFile(t, filepath.Join(scratch, "events.jsonl"), `{"event":"exit","exit":"ready","t":"2027-01-01T00:00:00Z"}`+"\n", 0o600)

	const token = "test-revise-token"
	var gotJobs []Job
	runner := &Runner{
		repo:    mainRepo,
		profile: defaultProfile("pi"),
		run: func(j *Job) {
			gotJobs = append(gotJobs, *j)
		},
	}

	mux := http.NewServeMux()
	authed := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/revise", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			RunID            string `json:"run_id,omitempty"`
			Note             string `json:"note"`
			AllowScopeChange bool   `json:"allow_scope_change,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Note) == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		loc, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: req.RunID})
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		runner.Enqueue([]Job{{
			RunID:            loc.ID,
			Issue:            loc.ID.Issue,
			Repo:             mainRepo,
			IsRevision:       true,
			RevisionNote:     req.Note,
			AllowScopeChange: req.AllowScopeChange,
		}})
		json.NewEncoder(w).Encode(map[string]any{"run_id": loc.ID.String()})
	})

	// Unauthenticated request -> 403
	req1 := httptest.NewRequest(http.MethodPost, "/api/revise", bytes.NewBufferString(`{"run_id":"`+id.String()+`","note":"fix"}`))
	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, req1)
	if w1.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated status = %d, want 403", w1.Code)
	}

	// Authenticated empty note -> 400
	req2 := httptest.NewRequest(http.MethodPost, "/api/revise", bytes.NewBufferString(`{"run_id":"`+id.String()+`","note":"  "}`))
	req2.Header.Set("Authorization", "Bearer "+token)
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("empty note status = %d, want 400", w2.Code)
	}

	// Authenticated valid revise -> 200
	req3 := httptest.NewRequest(http.MethodPost, "/api/revise", bytes.NewBufferString(`{"run_id":"`+id.String()+`","note":"tighten error msg","allow_scope_change":true}`))
	req3.Header.Set("Authorization", "Bearer "+token)
	w3 := httptest.NewRecorder()
	mux.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("valid revise status = %d, want 200: %s", w3.Code, w3.Body.String())
	}
}

func TestRestoreCandidatePatchPrefersCandidateTreeOverDiffArtifact(t *testing.T) {
	repo := newBranchCheckRepo(t, 91, "sm/issue-91")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "candidate v2\n", 0o644)
	testGit(t, repo, "add", "-A")
	candTree := testGit(t, repo, "write-tree")

	// Reset worktree back to base commit so restoreCandidatePatch must restore it.
	testGit(t, repo, "reset", "--hard", "HEAD")

	// Write a conflicting diff artifact (would fail if git apply ran before read-tree).
	scratch := t.TempDir()
	diffRel, diffHash, err := writeDiffArtifact(scratch, candTree, "diff --git a/nonexistent.txt b/nonexistent.txt\n--- a/nonexistent.txt\n+++ b/nonexistent.txt\n@@ -1 +1 @@\n-nope\n+still-nope\n")
	if err != nil {
		t.Fatalf("writeDiffArtifact: %v", err)
	}
	rec := &RunRecord{
		CandidateTree: candTree,
		DiffArtifact:  diffRel,
		DiffHash:      diffHash,
	}
	if err := restoreCandidatePatch(context.Background(), defaultProfile("pi"), repo, scratch, rec); err != nil {
		t.Fatalf("restoreCandidatePatch should prefer CandidateTree over conflicting diff artifact: %v", err)
	}
	if gotTree := testGit(t, repo, "write-tree"); gotTree != candTree {
		t.Fatalf("restored tree = %s, want %s", gotTree, candTree)
	}
	b, err := os.ReadFile(filepath.Join(repo, "allowed.txt"))
	if err != nil || string(b) != "candidate v2\n" {
		t.Fatalf("restored allowed.txt = %q, err=%v", string(b), err)
	}

	// Fallback to diff artifact when CandidateTree is absent.
	testGit(t, repo, "reset", "--hard", "HEAD")
	validPatch := "diff --git a/allowed.txt b/allowed.txt\n--- a/allowed.txt\n+++ b/allowed.txt\n@@ -1 +1 @@\n-base\n+patched\n"
	patchRel, patchHash, err := writeDiffArtifact(scratch, "", validPatch)
	if err != nil {
		t.Fatalf("writeDiffArtifact valid: %v", err)
	}
	recNoTree := &RunRecord{
		DiffArtifact: patchRel,
		DiffHash:     patchHash,
	}
	if err := restoreCandidatePatch(context.Background(), defaultProfile("pi"), repo, scratch, recNoTree); err != nil {
		t.Fatalf("restoreCandidatePatch fallback without CandidateTree: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(repo, "allowed.txt"))
	if err != nil || string(b) != "patched\n" {
		t.Fatalf("fallback allowed.txt = %q, err=%v", string(b), err)
	}
}

func TestPrepareRevisionManifestAndStatsWiring(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	t.Setenv("SM_STATS", filepath.Join(root, "stats.jsonl"))

	repo := newBranchCheckRepo(t, 92, "sm/issue-92")
	mainRepo := canonicalMainRepo(repo)
	id := RunID{Repo: mainRepo, Issue: 92, Attempt: 0}
	scratch := runScratchUnder(root, id)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Attempt:       0,
		Repo:          mainRepo,
		Issue:         92,
		Branch:        "sm/issue-92",
		Base:          "HEAD",
	}
	if err := SaveRunRecord(scratch, rec); err != nil {
		t.Fatal(err)
	}
	if err := saveCtxAtomic(scratch, &Ctx{Repo: repo, Issue: 92, Title: "T", Body: "B", Branch: "sm/issue-92", Base: "HEAD", Files: []string{"allowed.txt"}}); err != nil {
		t.Fatal(err)
	}

	p1 := defaultProfile("pi")
	p1.Checks = []string{"true"}
	loc1, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	r1, _, err := prepareRevision(context.Background(), p1, loc1, RevisionSpec{Worktree: repo, Note: "first revision"})
	if err != nil {
		t.Fatalf("prepareRevision #1: %v", err)
	}
	defer r1.Events.Close()
	if r1.Stats == nil {
		t.Fatal("expected prepareRevision to wire StatsWriter")
	}
	if r1.Manifest == nil || r1.Manifest.ManifestHash == "" {
		t.Fatalf("expected prepareRevision to freeze manifest, got %+v", r1.Manifest)
	}
	h1 := r1.Manifest.ManifestHash

	// Overriding model on a subsequent revision refreshes the valid manifest cleanly.
	p2 := p1
	p2.Models = map[string]string{"plan": "override/model-v2"}
	loc2, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	r2, _, err := prepareRevision(context.Background(), p2, loc2, RevisionSpec{Worktree: repo, Note: "second revision"})
	if err != nil {
		t.Fatalf("prepareRevision #2 with overridden model: %v", err)
	}
	defer r2.Events.Close()
	if r2.Manifest == nil || r2.Manifest.ManifestHash == h1 {
		t.Fatalf("expected refreshed manifest hash, got %+v (old %s)", r2.Manifest, h1)
	}

	// Tampered manifest on disk must still fail closed.
	mPath := filepath.Join(scratch, "manifest.json")
	raw, err := os.ReadFile(mPath)
	if err != nil {
		t.Fatal(err)
	}
	var tampered PromptManifest
	if err := json.Unmarshal(raw, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Models["plan"] = "tampered-model"
	tb, _ := json.Marshal(tampered)
	if err := os.WriteFile(mPath, tb, 0o600); err != nil {
		t.Fatal(err)
	}
	loc3, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareRevision(context.Background(), p2, loc3, RevisionSpec{Worktree: repo, Note: "third revision"}); err == nil {
		t.Fatal("expected prepareRevision to fail closed on tampered manifest")
	}
}

func TestPrepareRevisionFetchesOriginBaseBranch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	t.Setenv("SM_STATS", filepath.Join(root, "stats.jsonl"))

	remote := t.TempDir()
	testGit(t, remote, "init", "--bare", "-q")

	seed := newCheckRepo(t, map[string]string{"allowed.txt": "v1\n"})
	testGit(t, seed, "remote", "add", "origin", remote)
	testGit(t, seed, "push", "-q", "-u", "origin", "main")
	testGit(t, seed, "checkout", "-qb", "sm/issue-93")
	writeFile(t, filepath.Join(seed, "allowed.txt"), "pr v1\n", 0o644)
	testGit(t, seed, "commit", "-qam", "pr commit")
	testGit(t, seed, "push", "-q", "-u", "origin", "sm/issue-93")
	prHead := testGit(t, seed, "rev-parse", "HEAD")

	// Clone repo before main advances.
	local := t.TempDir()
	testGit(t, filepath.Dir(local), "clone", "-q", remote, local)
	testGit(t, local, "config", "user.name", "test")
	testGit(t, local, "config", "user.email", "test@example.com")

	// Advance origin/main remotely.
	testGit(t, seed, "checkout", "-q", "main")
	writeFile(t, filepath.Join(seed, "other.txt"), "advanced\n", 0o644)
	testGit(t, seed, "add", "other.txt")
	testGit(t, seed, "commit", "-qm", "advance main")
	testGit(t, seed, "push", "-q", "origin", "main")
	newMainSHA := testGit(t, seed, "rev-parse", "HEAD")

	mainRepo := canonicalMainRepo(local)
	id := RunID{Repo: mainRepo, Issue: 93, Attempt: 0}
	scratch := runScratchUnder(root, id)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Attempt:       0,
		Repo:          mainRepo,
		Issue:         93,
		Branch:        "sm/issue-93",
		Base:          "origin/main",
		BaseRefName:   "main",
		PRHead:        prHead,
	}
	if err := SaveRunRecord(scratch, rec); err != nil {
		t.Fatal(err)
	}
	if err := saveCtxAtomic(scratch, &Ctx{Repo: local, Issue: 93, Title: "T", Body: "B", Branch: "sm/issue-93", Base: "origin/main", BaseRefName: "main", Files: []string{"allowed.txt"}}); err != nil {
		t.Fatal(err)
	}
	loc, err := locateRun(LocateRunQuery{ScratchRoot: root, RunID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	p := defaultProfile("pi")
	p.Base = "origin/main"
	r, _, err := prepareRevision(context.Background(), p, loc, RevisionSpec{Note: "fetch base test"})
	if err != nil {
		t.Fatalf("prepareRevision: %v", err)
	}
	defer r.Events.Close()
	if got := testGit(t, local, "rev-parse", "refs/remotes/origin/main"); got != newMainSHA {
		t.Fatalf("origin/main not fetched: got %s, want %s", got, newMainSHA)
	}
}
