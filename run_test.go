package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testRun(t *testing.T, p Profile, c *Ctx, statsPath string) *Run {
	t.Helper()
	if c == nil {
		c = &Ctx{}
	}
	if c.Repo == "" {
		c.Repo = t.TempDir()
	}
	if c.Issue <= 0 {
		c.Issue = 1
	}
	if c.Scratch == "" {
		c.Scratch = t.TempDir()
	}
	repo := canonicalMainRepo(c.Repo)
	if repo == "" {
		repo = filepath.Clean(c.Repo)
	}
	attempt := 0
	if a, ok := issueBranchAttempt(c.Branch); ok {
		attempt = a
	}
	id := RunID{Repo: repo, Issue: c.Issue, Attempt: attempt}
	evPath := filepath.Join(c.Scratch, "events.jsonl")
	ev, err := NewEventWriter(evPath, id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ev.Close() })
	var sw *StatsWriter
	if statsPath != "" {
		sw = NewStatsWriter(statsPath, id)
	}
	if p.Provider == "" {
		p = defaultProfile("pi")
	}
	b := NewBudget(p.RunLimit, p.SessionLimit)
	b.Seed(c.Cost, c.CostUnknown)
	r, err := NewRun(id, p, context.Background(), RunOptions{
		Ctx:             c,
		Events:          ev,
		Stats:           sw,
		Budget:          b,
		Sandbox:         SandboxConfig{Mode: "bwrap", Off: true},
		ScratchDir:      c.Scratch,
		ExplicitScratch: true,
		Rounds:          c.Rounds,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunIDStringRoundTripAndCanonicalRepo(t *testing.T) {
	id := RunID{Repo: "/work/my-repo", Issue: 42, Attempt: 2}
	s := id.String()
	if s == "" || strings.ContainsAny(s, "/+=") {
		t.Fatalf("RunID.String() not URL-safe: %q", s)
	}
	got, err := ParseRunID(s)
	if err != nil {
		t.Fatalf("ParseRunID: %v", err)
	}
	if got.Repo != filepath.Clean(id.Repo) || got.Issue != id.Issue || got.Attempt != id.Attempt {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, id)
	}
	for _, bad := range []string{"", "not-base64!", "e30"} {
		if _, err := ParseRunID(bad); err == nil {
			t.Errorf("ParseRunID(%q) succeeded, want error", bad)
		}
	}
	for _, tc := range []struct {
		branch  string
		attempt int
		ok      bool
	}{
		{"sm/issue-7", 0, true},
		{"sm/issue-7-2", 2, true},
		{"sm/issue-7-0", 0, false},
		{"main", 0, false},
	} {
		a, ok := issueBranchAttempt(tc.branch)
		if a != tc.attempt || ok != tc.ok {
			t.Errorf("issueBranchAttempt(%q) = (%d, %v), want (%d, %v)", tc.branch, a, ok, tc.attempt, tc.ok)
		}
	}
}

func TestBudgetConcurrentReserveCommitSpend(t *testing.T) {
	b := NewBudget(5.0, 1.0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	totalCommitted := 0.0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				res, ok := b.Reserve(0.5)
				if !ok {
					return
				}
				snap := b.Snapshot()
				if snap.Spent+snap.Reserved > 5.0+1e-9 {
					t.Errorf("budget over-reserved: spent=%v reserved=%v", snap.Spent, snap.Reserved)
				}
				if res.Limit <= 0 {
					t.Errorf("non-positive reservation limit: %v", res.Limit)
				}
				cost := 0.25
				if cost > res.Limit {
					cost = res.Limit
				}
				b.Commit(res, cost, true)
				b.Commit(res, cost, true) // double commit must be idempotent
				mu.Lock()
				totalCommitted += cost
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	snap := b.Snapshot()
	if snap.Reserved != 0 {
		t.Fatalf("reserved after all commits = %v, want 0", snap.Reserved)
	}
	if snap.Spent < totalCommitted-1e-9 || snap.Spent > totalCommitted+1e-9 {
		t.Fatalf("spent = %v, want %v", snap.Spent, totalCommitted)
	}
	// Unknown usage taints and blocks future reserves.
	b2 := NewBudget(10.0, 1.0)
	res, ok := b2.Reserve(1.0)
	if !ok {
		t.Fatal("initial reserve failed")
	}
	b2.Commit(res, 0, false)
	if !b2.Tainted() {
		t.Fatal("unknown commit did not taint budget")
	}
	if _, ok := b2.Reserve(1.0); ok {
		t.Fatal("tainted budget allowed reserve")
	}
	// Zero limit allows unlimited reservations while still tracking spend.
	b3 := NewBudget(0, 2.0)
	res3, ok := b3.Reserve(2.0)
	if !ok || res3.Limit != 2.0 {
		t.Fatalf("zero-limit reserve = (%+v, %v)", res3, ok)
	}
	b3.Commit(res3, 1.5, true)
	b3.Spend(0.5, true)
	if got := b3.Snapshot().Spent; got != 2.0 {
		t.Fatalf("zero-limit spent = %v, want 2.0", got)
	}
}

func TestEventWriterConcurrentEmit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	id := RunID{Repo: "/repo/a", Issue: 12, Attempt: 1}
	var stderr bytes.Buffer
	w, err := NewEventWriter(path, id, &stderr, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	const workers = 16
	const perWorker = 25
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				if err := w.Emit(map[string]any{"event": "tick", "w": worker, "j": j}); err != nil {
					t.Errorf("Emit failed: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != workers*perWorker {
		t.Fatalf("got %d lines, want %d", len(lines), workers*perWorker)
	}
	for _, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		if obj["run_id"] != id.String() || obj["t"] == "" {
			t.Fatalf("missing metadata in line %v", obj)
		}
	}
}

func TestStatsWriterConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.jsonl")
	var wg sync.WaitGroup
	const runs = 8
	const perRun = 15
	for i := 1; i <= runs; i++ {
		wg.Add(1)
		go func(issue int) {
			defer wg.Done()
			id := RunID{Repo: "/repo/shared", Issue: issue, Attempt: 0}
			w := NewStatsWriter(path, id)
			for j := 0; j < perRun; j++ {
				if err := w.Write(&Stats{State: "execute", CostUSD: 0.1}); err != nil {
					t.Errorf("StatsWriter.Write: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != runs*perRun {
		t.Fatalf("got %d stats lines, want %d", len(lines), runs*perRun)
	}
	for _, line := range lines {
		var st Stats
		if err := json.Unmarshal([]byte(line), &st); err != nil || st.RunID == "" || st.Issue <= 0 {
			t.Fatalf("invalid stats line %q: %v", line, err)
		}
	}
}

func TestRunConcurrentIsolation(t *testing.T) {
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func(issue int) {
			defer wg.Done()
			p := defaultProfile("pi")
			p.Provider = "pi"
			p.RunLimit = 10
			scratch := t.TempDir()
			c := &Ctx{Repo: t.TempDir(), Issue: issue, Scratch: scratch}
			r := testRun(t, p, c, filepath.Join(scratch, "stats.jsonl"))
			table := fake(t, map[State]func(*Run) Out{
				Plan:    func(r *Run) Out { return Direct },
				Execute: func(r *Run) Out { r.Budget.Spend(0.2, true); return Ok },
			})
			r.Steps = table
			if exit := run(r, Prepare); exit != Ready {
				t.Errorf("issue %d exit = %v, want ready", issue, exit)
			}
			rec, err := LoadRunRecord(scratch)
			if err != nil || rec.Issue != issue || rec.Rounds != 1 {
				t.Errorf("issue %d record = %+v, err=%v", issue, rec, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestRunRecordRoundTripVersionAndAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	id := RunID{Repo: "/repo/test", Issue: 9, Attempt: 1}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Attempt:       1,
		Repo:          id.Repo,
		Issue:         9,
		Branch:        "sm/issue-9-1",
		Base:          "origin/main",
		BaseSHA:       "deadbeef",
		CandidateTree: "tree1",
		ReviewedTree:  "tree1",
		DiffArtifact:  "artifacts/diff-tree1.patch",
		DiffHash:      "abcd",
		PR:            "42",
		PRHead:        "cafe",
		FollowUps:     []string{"https://example/issues/10"},
		Visits:        map[string]int{"execute": 2},
		Rounds:        3,
		Annotations:   map[string]any{"needs_re_review": false},
	}
	if err := SaveRunRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadRunRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RunID != rec.RunID || loaded.CandidateTree != "tree1" || loaded.Rounds != 3 || loaded.PRHead != "cafe" {
		t.Fatalf("loaded = %+v", loaded)
	}
	// Future schema version rejected.
	badDir := t.TempDir()
	os.WriteFile(filepath.Join(badDir, runRecordFile), []byte(`{"schema_version":999}`), 0o600)
	if _, err := LoadRunRecord(badDir); err == nil {
		t.Fatal("accepted future schema_version")
	}
	// Mismatched RunID rejected.
	os.WriteFile(filepath.Join(badDir, runRecordFile), []byte(`{"schema_version":1,"run_id":"`+id.String()+`","repo":"/other","issue":9,"attempt":1}`), 0o600)
	if _, err := LoadRunRecord(badDir); err == nil {
		t.Fatal("accepted mismatched repo in run.json")
	}
	// Legacy ctx.json migration.
	legacyDir := t.TempDir()
	os.WriteFile(filepath.Join(legacyDir, "ctx.json"), []byte(`{"Repo":"/repo/legacy","Issue":5,"Branch":"sm/issue-5-2","Rounds":2}`), 0o600)
	mig, err := LoadRunRecord(legacyDir)
	if err != nil || mig.Issue != 5 || mig.Attempt != 2 || mig.Rounds != 2 {
		t.Fatalf("legacy migration = %+v, %v", mig, err)
	}
}

func TestRoundsPersistentVisitsInvocationScoped(t *testing.T) {
	dir := t.TempDir()
	c := &Ctx{Repo: dir, Scratch: dir, Issue: 7}
	r := testRun(t, defaultProfile("pi"), c, "")
	r.Steps = fake(t, map[State]func(*Run) Out{
		Plan:    func(*Run) Out { return Direct },
		Execute: func(*Run) Out { return Ok },
		Check:   func(*Run) Out { return Fail },
	})
	if exit := run(r, Prepare); exit != GaveUp {
		t.Fatalf("first run exit = %v, want gave-up", exit)
	}
	if r.Rounds != maxExecute {
		t.Fatalf("first run Rounds = %d, want %d", r.Rounds, maxExecute)
	}
	// Resume in a new Run: both Visits and Rounds are restored by default.
	r2 := testRun(t, defaultProfile("pi"), &Ctx{Repo: dir, Scratch: dir, Issue: 7}, "")
	r2.Steps = fake(t, map[State]func(*Run) Out{
		Execute: func(*Run) Out { return Ok },
		Check:   func(*Run) Out { return Pass },
		Review:  func(*Run) Out { return Pass },
		Publish: func(*Run) Out { return Ok },
	})
	s, err := resume(r2, "execute")
	if err != nil || s != Execute {
		t.Fatalf("resume = %v, %v", s, err)
	}
	if r2.Visits[Execute] != maxExecute || r2.Rounds != maxExecute {
		t.Fatalf("after resume: Visits[Execute]=%d Rounds=%d, want %d/%d", r2.Visits[Execute], r2.Rounds, maxExecute, maxExecute)
	}
	if exit := run(r2, s); exit != Ready {
		t.Fatalf("resumed run exit = %v, want ready", exit)
	}
	if r2.Rounds != maxExecute+1 {
		t.Fatalf("final Rounds = %d, want %d", r2.Rounds, maxExecute+1)
	}
}

func TestResumePreservesVisitsForCheckFail(t *testing.T) {
	dir := t.TempDir()
	c := &Ctx{Repo: dir, Scratch: dir, Issue: 8}
	r := testRun(t, defaultProfile("pi"), c, "")
	r.Steps = fake(t, map[State]func(*Run) Out{
		Plan:    func(*Run) Out { return Direct },
		Execute: func(*Run) Out { return Ok },
		Check:   func(*Run) Out { return Fail },
	})
	if exit := run(r, Prepare); exit != GaveUp {
		t.Fatalf("first run exit = %v, want gave-up", exit)
	}
	execCalls := 0
	r2 := testRun(t, defaultProfile("pi"), &Ctx{Repo: dir, Scratch: dir, Issue: 8}, "")
	r2.Steps = fake(t, map[State]func(*Run) Out{
		Execute: func(*Run) Out { execCalls++; return Ok },
		Check:   func(*Run) Out { return Fail },
	})
	s, err := resume(r2, "check")
	if err != nil || s != Check {
		t.Fatalf("resume = %v, %v", s, err)
	}
	if exit := run(r2, s); exit != GaveUp {
		t.Fatalf("resumed run exit = %v, want gave-up", exit)
	}
	if execCalls != 0 {
		t.Fatalf("resumed check failure ran execute %d times, want 0 (maxExecute enforced from restored Visits)", execCalls)
	}
}

func TestPlanRefusesScopeChangeWhenLocked(t *testing.T) {
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cost := 0.1
	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit = 1, 5

	widen := `{"status":"plan","objective":"revise","points":["p1"],"points_derived":false,"files":["allowed.txt","extra.txt"],"verification":"default","needs_investigation":false,"fits_one_pr":true,"units":[]}`
	t.Setenv("SM_TEST_STDOUT", piOutput(t, widen, &cost))
	c := &Ctx{Repo: bin, Scratch: t.TempDir(), Issue: 1, Files: []string{"allowed.txt"}, IsRevision: true, AllowScopeChange: false}
	r := testRun(t, p, c, filepath.Join(bin, "stats.jsonl"))
	if got := plan(r); got != Blocked {
		t.Fatalf("locked revision widening plan = %v, want Blocked", got)
	}
	if len(c.Files) != 1 || c.Files[0] != "allowed.txt" {
		t.Fatalf("locked revision mutated Files: %+v", c.Files)
	}

	// Same files allowed when within existing scope.
	same := `{"status":"plan","objective":"revise","points":["p1"],"points_derived":false,"files":["allowed.txt"],"verification":"default","needs_investigation":false,"fits_one_pr":true,"units":[]}`
	t.Setenv("SM_TEST_STDOUT", piOutput(t, same, &cost))
	c.rejected = ""
	if got := plan(r); got != Direct {
		t.Fatalf("locked revision in-scope plan = %v, want Direct", got)
	}

	// Widening succeeds when AllowScopeChange is true.
	t.Setenv("SM_TEST_STDOUT", piOutput(t, widen, &cost))
	c.AllowScopeChange = true
	if got := plan(r); got != Direct || len(c.Files) != 2 || c.Files[1] != "extra.txt" {
		t.Fatalf("unlocked revision widening plan = %v, Files=%+v", got, c.Files)
	}
}

func TestSyncAttemptRelocatesDefaultScratch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SM_SCRATCH_ROOT", root)
	repo := t.TempDir()
	id0 := RunID{Repo: repo, Issue: 15, Attempt: 0}
	scratch0 := runScratch(id0)
	ev, err := NewEventWriter(filepath.Join(scratch0, "events.jsonl"), id0, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	sw := NewStatsWriter(filepath.Join(root, "stats.jsonl"), id0)
	c := &Ctx{Repo: repo, Issue: 15, Scratch: scratch0}
	r, err := NewRun(id0, defaultProfile("pi"), context.Background(), RunOptions{
		Ctx:             c,
		Events:          ev,
		Stats:           sw,
		ScratchDir:      scratch0,
		ExplicitScratch: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.SyncAttempt(2)
	wantScratch := runScratch(RunID{Repo: repo, Issue: 15, Attempt: 2})
	if r.ID.Attempt != 2 || r.Record.Attempt != 2 || r.scratchDir != wantScratch || r.Ctx.Scratch != wantScratch {
		t.Fatalf("SyncAttempt did not sync state: id=%+v rec=%+v scratch=%q ctx=%q want=%q", r.ID, r.Record, r.scratchDir, r.Ctx.Scratch, wantScratch)
	}
	r.Event(map[string]any{"event": "after-sync"})
	b, err := os.ReadFile(filepath.Join(wantScratch, "events.jsonl"))
	if err != nil || !strings.Contains(string(b), `"attempt":2`) {
		t.Fatalf("relocated events.jsonl missing synced attempt: %s %v", b, err)
	}
}
