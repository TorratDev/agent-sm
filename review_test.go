package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewProfileValidation(t *testing.T) {
	validJSON := `{
		"provider": "pi",
		"checks": ["go test ./..."],
		"session_limit": 2,
		"run_limit": 20,
		"timeout_minutes": 60,
		"base": "origin/main",
		"review": {
			"reviewers": [
				{"name": "correctness", "model": "opencode-go/deepseek-v4.1-flash", "lens": "correctness"},
				{"name": "simplicity", "lens": "simplicity"},
				{"name": "security", "model": "opencode-go/glm-5.3-flash", "lens": "security"}
			],
			"quorum": 2,
			"max_parallel": 3,
			"reconcile_model": "opencode-go/glm-5.3-flash"
		}
	}`
	p, err := decodeProfile([]byte(validJSON), "")
	if err != nil {
		t.Fatalf("decodeProfile valid: %v", err)
	}
	if err := p.validate(); err != nil {
		t.Fatalf("validate valid: %v", err)
	}
	if len(p.Review.Reviewers) != 3 || p.Review.Quorum != 2 || p.Review.MaxParallel != 3 {
		t.Fatalf("unexpected decoded ReviewPanel: %+v", p.Review)
	}

	// queuedProfile round-trips ReviewPanel without sharing slice backing arrays.
	qp, err := queuedProfile(runRequest{Repo: t.TempDir(), Language: "server"}, p)
	if err != nil {
		t.Fatalf("queuedProfile: %v", err)
	}
	qp.Review.Reviewers[0].Name = "mutated"
	if p.Review.Reviewers[0].Name == "mutated" {
		t.Fatal("queuedProfile mutated base Profile.Review.Reviewers")
	}

	invalidCases := []struct {
		name string
		edit func(*Profile)
	}{
		{"unknown lens", func(p *Profile) { p.Review.Reviewers[0].Lens = "style" }},
		{"empty reviewer name", func(p *Profile) { p.Review.Reviewers[0].Name = "" }},
		{"duplicate reviewer name case-insensitive", func(p *Profile) { p.Review.Reviewers[1].Name = "CORRECTNESS" }},
		{"bad reviewer model", func(p *Profile) { p.Review.Reviewers[0].Model = "bad model!" }},
		{"quorum > len", func(p *Profile) { p.Review.Quorum = 4 }},
		{"quorum < 0", func(p *Profile) { p.Review.Quorum = -1 }},
		{"max_parallel > 3", func(p *Profile) { p.Review.MaxParallel = 4 }},
		{"max_parallel < 0", func(p *Profile) { p.Review.MaxParallel = -1 }},
		{"bad reconcile_model", func(p *Profile) { p.Review.ReconcileModel = "bad model!" }},
		{"quorum without reviewers", func(p *Profile) {
			p.Review.Reviewers = nil
			p.Review.Quorum = 1
		}},
	}
	for _, tc := range invalidCases {
		cp, _ := decodeProfile([]byte(validJSON), "")
		tc.edit(&cp)
		if err := cp.validate(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}

func TestReviewFindingsValidation(t *testing.T) {
	// Valid PASS with nit.
	passWithNit := `{"verdict":"PASS","reasons":["looks good"],"findings":[{"severity":"nit","path":"a.go","line":10,"problem":"minor naming","fix":"rename x"}]}`
	var out reviewOutput
	if err := validateResult([]byte(passWithNit), reviewSchema, &out); err != nil {
		t.Fatalf("schema validate PASS with nit: %v", err)
	}
	if err := validateReviewOutput(out); err != nil {
		t.Fatalf("validateReviewOutput PASS with nit: %v", err)
	}

	// PASS with blocker -> rejected.
	passWithBlocker := `{"verdict":"PASS","reasons":["ok"],"findings":[{"severity":"blocker","path":"a.go","line":10,"problem":"nil deref","fix":"check nil"}]}`
	out = reviewOutput{}
	if err := validateResult([]byte(passWithBlocker), reviewSchema, &out); err != nil {
		t.Fatalf("schema validate PASS with blocker: %v", err)
	}
	if err := validateReviewOutput(out); err == nil {
		t.Fatal("expected PASS with blocker to fail validateReviewOutput")
	}

	// REVISE nit-only -> rejected.
	reviseNitOnly := `{"verdict":"REVISE","reasons":["nit"],"findings":[{"severity":"nit","path":"a.go","line":1,"problem":"style","fix":"format"}]}`
	out = reviewOutput{}
	if err := validateResult([]byte(reviseNitOnly), reviewSchema, &out); err != nil {
		t.Fatalf("schema validate REVISE nit-only: %v", err)
	}
	if err := validateReviewOutput(out); err == nil {
		t.Fatal("expected REVISE nit-only to fail validateReviewOutput")
	}

	// Legacy REVISE without findings -> accepted.
	legacyRevise := `{"verdict":"REVISE","reasons":["fix missing test"]}`
	out = reviewOutput{}
	if err := validateResult([]byte(legacyRevise), reviewSchema, &out); err != nil {
		t.Fatalf("schema validate legacy REVISE: %v", err)
	}
	if err := validateReviewOutput(out); err != nil {
		t.Fatalf("validateReviewOutput legacy REVISE: %v", err)
	}

	// Line <= 0 -> rejected.
	badLine := `{"verdict":"REVISE","reasons":["bug"],"findings":[{"severity":"blocker","path":"a.go","line":0,"problem":"bug","fix":"fix"}]}`
	out = reviewOutput{}
	if err := validateResult([]byte(badLine), reviewSchema, &out); err != nil {
		t.Fatalf("schema validate badLine: %v", err)
	}
	if err := validateReviewOutput(out); err == nil {
		t.Fatal("expected line=0 to fail validateReviewOutput")
	}
}

func TestReviewPanelUnanimousPassPrecedence(t *testing.T) {
	blocker := ReviewFinding{Severity: "blocker", Path: "main.go", Line: 42, Problem: "nil deref", Fix: "guard nil"}
	nit := ReviewFinding{Severity: "nit", Path: "main.go", Line: 5, Problem: "typo", Fix: "fix typo"}

	// 2 PASS + 1 REVISE(blocker) -> Fail, feedback has only blockers, nits separated.
	agg := aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Lens: "correctness", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}, Nits: []ReviewFinding{nit}},
		{Reviewer: "r2", Lens: "simplicity", Out: "ok", Verdict: "PASS", Reasons: []string{"clean"}},
		{Reviewer: "r3", Lens: "security", Out: "ok", Verdict: "REVISE", Reasons: []string{"nil"}, Findings: []ReviewFinding{blocker}},
	}, 3, false)
	if agg.out != Fail || agg.verdict != "REVISE" {
		t.Fatalf("2 PASS + 1 REVISE: got (%v, %s), want (Fail, REVISE)", agg.out, agg.verdict)
	}
	if !strings.Contains(agg.feedback, "nil deref") || strings.Contains(agg.feedback, "typo") {
		t.Fatalf("feedback should contain blocker and exclude nit: %q", agg.feedback)
	}
	if len(agg.nits) != 1 || agg.nits[0].Problem != "typo" {
		t.Fatalf("expected 1 separated nit, got %+v", agg.nits)
	}

	// PASS + ESCALATE -> Escalate.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "ok", Verdict: "ESCALATE", Reasons: []string{"need human"}},
	}, 2, false)
	if agg.out != Escalate {
		t.Fatalf("PASS + ESCALATE: got %v, want Escalate", agg.out)
	}

	// Mixed SPLIT -> Escalate; all SPLIT -> Split.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "ok", Verdict: "SPLIT", Reasons: []string{"too big"}},
	}, 2, false)
	if agg.out != Escalate {
		t.Fatalf("mixed SPLIT: got %v, want Escalate", agg.out)
	}
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "SPLIT", Reasons: []string{"part 2"}},
		{Reviewer: "r2", Out: "ok", Verdict: "SPLIT", Reasons: []string{"part 2"}},
	}, 2, false)
	if agg.out != Split {
		t.Fatalf("all SPLIT: got %v, want Split", agg.out)
	}

	// 3 PASS with overlapping remaining -> Pass with deduplicated union.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}, Remaining: []string{"a", "b"}},
		{Reviewer: "r2", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}, Remaining: []string{"b", "c"}},
		{Reviewer: "r3", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}},
	}, 3, false)
	if agg.out != Pass || len(agg.remaining) != 3 || agg.remaining[0] != "a" || agg.remaining[1] != "b" || agg.remaining[2] != "c" {
		t.Fatalf("3 PASS remaining union: got out=%v remaining=%v", agg.out, agg.remaining)
	}

	// Executor partial + all PASS empty remaining -> Invalid.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}},
	}, 1, true)
	if agg.out != Invalid {
		t.Fatalf("executor partial + empty remaining: got %v, want Invalid", agg.out)
	}

	// Fail-closed infra outcomes: OverBudget, Timeout, Invalid, below-quorum.
	if agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "over-budget"},
	}, 2, false); agg.out != OverBudget {
		t.Fatalf("OverBudget precedence: got %v, want OverBudget", agg.out)
	}
	if agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "timeout"},
	}, 2, false); agg.out != Timeout {
		t.Fatalf("Timeout precedence: got %v, want Timeout", agg.out)
	}
	if agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "invalid", Err: "bad json"},
	}, 2, false); agg.out != Invalid {
		t.Fatalf("Invalid precedence: got %v, want Invalid", agg.out)
	}
	if agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
	}, 2, false); agg.out != Escalate {
		t.Fatalf("below quorum: got %v, want Escalate", agg.out)
	}
}

func TestReviewPanelConflictDetectionAndValidation(t *testing.T) {
	b1 := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use mutex"}
	b2 := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use channel"}

	// Identical blocker sets -> no reconcile needed.
	agg := aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1}},
		{Reviewer: "r2", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1}},
	}, 2, false)
	if agg.needsReconcile || agg.out != Fail {
		t.Fatalf("identical REVISE sets: needsReconcile=%v out=%v", agg.needsReconcile, agg.out)
	}

	// Conflicting REVISE sets -> needsReconcile=true.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1}},
		{Reviewer: "r2", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b2}},
	}, 2, false)
	if !agg.needsReconcile {
		t.Fatal("expected needsReconcile=true for conflicting REVISE fixes")
	}

	// validateReconciledFindings: merged fix preserving input blocker passes.
	merged := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use mutex or atomic"}
	if err := validateReconciledFindings([]ReviewFinding{b1, b2}, []ReviewFinding{merged}); err != nil {
		t.Fatalf("validateReconciledFindings valid: %v", err)
	}
	// Dropped blocker -> rejected.
	if err := validateReconciledFindings([]ReviewFinding{b1}, nil); err == nil {
		t.Fatal("expected dropped blocker to fail validateReconciledFindings")
	}
	// Extra scope-expanding finding -> rejected.
	extra := ReviewFinding{Severity: "blocker", Path: "b.go", Line: 99, Problem: "new thing", Fix: "refactor"}
	if err := validateReconciledFindings([]ReviewFinding{b1}, []ReviewFinding{b1, extra}); err == nil {
		t.Fatal("expected extra finding to fail validateReconciledFindings")
	}

	// Disjoint blockers across lenses union cleanly without triggering conflict/reconcile.
	disjoint := ReviewFinding{Severity: "blocker", Path: "b.go", Line: 20, Problem: "missing auth check", Fix: "verify token"}
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r-corr", Lens: "correctness", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1}},
		{Reviewer: "r-sec", Lens: "security", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{disjoint}},
	}, 2, false)
	if agg.needsReconcile || agg.out != Fail || agg.verdict != "REVISE" || len(agg.blockers) != 2 {
		t.Fatalf("disjoint blockers: needsReconcile=%v out=%v verdict=%q blockers=%+v", agg.needsReconcile, agg.out, agg.verdict, agg.blockers)
	}
	if !strings.Contains(agg.feedback, "use mutex") || !strings.Contains(agg.feedback, "verify token") {
		t.Fatalf("disjoint blockers missing from feedback: %q", agg.feedback)
	}

	// Normalized identical fixes for the same blocker identity do not conflict.
	b1Whitespace := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "  use   mutex "}
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1}},
		{Reviewer: "r2", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{b1Whitespace}},
	}, 2, false)
	if agg.needsReconcile || agg.out != Fail {
		t.Fatalf("whitespace-normalized identical fixes should not conflict: needsReconcile=%v out=%v", agg.needsReconcile, agg.out)
	}
}

func TestReviewPanelQuorumSurvival(t *testing.T) {
	nitValid := ReviewFinding{Severity: "nit", Path: "a.go", Line: 2, Problem: "valid nit", Fix: "rename"}
	nitFailed := ReviewFinding{Severity: "nit", Path: "b.go", Line: 3, Problem: "failed nit", Fix: "ignore"}

	// 3 reviewers, quorum=2: survives 1 timeout.
	agg := aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}, Nits: []ReviewFinding{nitValid}},
		{Reviewer: "r2", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}},
		{Reviewer: "r3", Out: "timeout", Nits: []ReviewFinding{nitFailed}},
	}, 2, false)
	if agg.out != Pass || agg.verdict != "PASS" {
		t.Fatalf("3 reviewers quorum=2 with 1 timeout: got (%v, %s), want (Pass, PASS)", agg.out, agg.verdict)
	}
	if len(agg.nits) != 1 || agg.nits[0].Problem != "valid nit" {
		t.Fatalf("expected only nits from valid reviewers, got %+v", agg.nits)
	}

	// 3 reviewers, quorum=2: survives 1 invalid.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS", Reasons: []string{"ok"}},
		{Reviewer: "r2", Out: "ok", Verdict: "REVISE", Findings: []ReviewFinding{{Severity: "blocker", Path: "x.go", Line: 4, Problem: "bug", Fix: "fix"}}},
		{Reviewer: "r3", Out: "invalid", Err: "bad json"},
	}, 2, false)
	if agg.out != Fail || agg.verdict != "REVISE" {
		t.Fatalf("3 reviewers quorum=2 with 1 invalid: got (%v, %s), want (Fail, REVISE)", agg.out, agg.verdict)
	}

	// 3 reviewers, quorum=2: 1 valid + 1 timeout + 1 invalid -> below quorum, Timeout wins over Invalid.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "invalid", Err: "bad json"},
		{Reviewer: "r3", Out: "timeout"},
	}, 2, false)
	if agg.out != Timeout {
		t.Fatalf("below quorum with timeout+invalid: got %v, want Timeout", agg.out)
	}

	// Cancelled always fails closed even when quorum is otherwise met.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r3", Out: "cancelled"},
	}, 2, false)
	if agg.out != Cancelled {
		t.Fatalf("cancelled with quorum met: got %v, want Cancelled", agg.out)
	}

	// OverBudget always fails closed even when quorum is otherwise met.
	agg = aggregateReview([]ReviewOutcome{
		{Reviewer: "r1", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r2", Out: "ok", Verdict: "PASS"},
		{Reviewer: "r3", Out: "over-budget"},
	}, 2, false)
	if agg.out != OverBudget {
		t.Fatalf("over-budget with quorum met: got %v, want OverBudget", agg.out)
	}
}

func TestReviewLensPromptsAndReReview(t *testing.T) {
	p := defaultProfile("pi")
	for _, lens := range []string{"correctness", "contracts", "simplicity", "security"} {
		st := steps[Review]
		st.Role = "reviewer"
		st.Schema = reviewSchema
		tree, err := compilePrompt(PromptInput{
			State:   Review,
			Step:    st,
			Profile: p,
			Role:    "reviewer",
			Lens:    lens,
		})
		if err != nil {
			t.Fatalf("compilePrompt(%s): %v", lens, err)
		}
		sys := tree.System
		if !strings.Contains(strings.ToLower(sys), "lens: "+lens) {
			t.Fatalf("compilePrompt(%s) missing lens header", lens)
		}
		if !strings.Contains(strings.ToLower(sys), "scope") || !strings.Contains(strings.ToLower(sys), "re-review") {
			t.Fatalf("compilePrompt(%s) missing scope/re-review guidance", lens)
		}
	}
	recStep := steps[Review]
	recStep.Role = "reviewer-reconcile"
	recStep.Schema = reconcileSchema
	recTree, err := compilePrompt(PromptInput{
		State:   Review,
		Step:    recStep,
		Profile: p,
		Role:    "reviewer-reconcile",
	})
	if err != nil {
		t.Fatalf("compilePrompt(reviewer-reconcile): %v", err)
	}
	recSys := recTree.System
	if !strings.Contains(recSys, "Never drop any blocker finding") {
		t.Fatalf("reconcile prompt missing invariant: %s", recSys)
	}

	r := &Run{
		ID:      RunID{Repo: t.TempDir(), Issue: 5},
		Profile: p,
		Ctx:     &Ctx{Issue: 5, Title: "Test", LastRevise: "- fix bug", Diff: "diff --git a/a.go b/a.go"},
	}
	extra, untrusted := reviewDispatchInputs(r)
	if !strings.Contains(extra, "entire PR delta against base") || untrusted["feedback"] != "- fix bug" || untrusted["diff"] == "" {
		t.Fatalf("unexpected reviewDispatchInputs: extra=%q untrusted=%+v", extra, untrusted)
	}
}

func TestReadRunReviewPanel(t *testing.T) {
	dir := t.TempDir()
	id := RunID{Repo: dir, Issue: 77, Attempt: 0}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Attempt:       0,
		Repo:          dir,
		Issue:         77,
		Rounds:        2,
		ReviewVerdict: "PASS",
		Reviewers: []ReviewOutcome{
			{Reviewer: "c", Lens: "correctness", Model: piDecisionModel, Verdict: "PASS", CostUSD: 0.12, Round: 2},
			{Reviewer: "s", Lens: "security", Model: piWorkModel, Verdict: "PASS", CostUSD: 0.08, Round: 2},
		},
		ReviewNits: []ReviewFinding{
			{Severity: "nit", Path: "x.go", Line: 3, Problem: "nit", Fix: "polish"},
		},
	}
	if err := SaveRunRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	ew, err := NewEventWriter(filepath.Join(dir, "events.jsonl"), id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = ew.Emit(map[string]any{"state": "review", "out": "pass", "cost_usd": 0.20})
	_ = ew.Close()

	rs, ok := readRun(dir, time.Now())
	if !ok {
		t.Fatal("readRun returned false")
	}
	if rs.ReviewVerdict != "PASS" || len(rs.Reviewers) != 2 || len(rs.ReviewNits) != 1 {
		t.Fatalf("unexpected runSummary review fields: %+v", rs)
	}
}

func TestReviewPanelParallelThreeIntegration(t *testing.T) {
	bin := t.TempDir()
	piPath := filepath.Join(bin, "pi")
	one := 0.05
	passJSON, _ := json.Marshal(map[string]any{
		"verdict":   "PASS",
		"reasons":   []string{"ok"},
		"remaining": []string{},
		"findings":  []map[string]any{{"severity": "nit", "path": "a.go", "line": 1, "problem": "minor", "fix": "polish"}},
	})
	body := "#!/bin/sh\nprintf '%s' '" + strings.ReplaceAll(piOutput(t, string(passJSON), &one), "'", "'\\''") + "'\n"
	writeFile(t, piPath, body, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := t.TempDir()
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	p.Review = ReviewPanel{
		Reviewers: []Reviewer{
			{Name: "r-corr", Model: piDecisionModel, Lens: "correctness"},
			{Name: "r-simp", Model: piWorkModel, Lens: "simplicity"},
			{Name: "r-sec", Model: piDecisionModel, Lens: "security"},
		},
		MaxParallel: 3,
	}
	r, err := NewRun(RunID{Repo: repo, Issue: 99, Attempt: 0}, p, context.Background(), RunOptions{
		ScratchDir: t.TempDir(),
		Sandbox:    SandboxConfig{Off: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Ctx.Title = "Panel test"
	r.Ctx.Diff = "diff --git a/a.go b/a.go"

	items := make([]agentWorkItem, 3)
	for i, rev := range p.Review.Reviewers {
		items[i] = agentWorkItem{
			ID: rev.Name,
			Spec: agentSpec{
				State:  Review,
				Name:   rev.Name,
				Role:   "reviewer",
				Lens:   rev.Lens,
				Model:  rev.Model,
				Schema: reviewSchema,
				Edit:   false,
			},
			Prompt: "review",
		}
	}
	results := runParallel(r, items, 3)
	for i, wr := range results {
		if wr.Out != Ok {
			t.Fatalf("worker %d failed: %v %v", i, wr.Out, wr.Err)
		}
	}
}

func TestRunReviewReconcileUsesUntrustedFindingsSlot(t *testing.T) {
	bin := t.TempDir()
	captured := filepath.Join(t.TempDir(), "captured-prompt.md")
	one := 0.05
	b1 := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use mutex"}
	b2 := ReviewFinding{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use channel"}
	reconcileJSON, _ := json.Marshal(map[string]any{
		"verdict":  "REVISE",
		"reasons":  []string{"merged"},
		"findings": []ReviewFinding{{Severity: "blocker", Path: "a.go", Line: 10, Problem: "race", Fix: "use mutex or channel"}},
	})
	body := "#!/bin/sh\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    @*) cp \"${arg#@}\" \"" + captured + "\" ;;\n  esac\ndone\nprintf '%s' '" + strings.ReplaceAll(piOutput(t, string(reconcileJSON), &one), "'", "'\\''") + "'\n"
	writeFile(t, filepath.Join(bin, "pi"), body, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.Review.ReconcileModel = piDecisionModel
	r, err := NewRun(RunID{Repo: t.TempDir(), Issue: 101, Attempt: 0}, p, context.Background(), RunOptions{
		ScratchDir: t.TempDir(),
		Sandbox:    SandboxConfig{Off: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Ctx.rejected = "stale rejection from prior invalid round"

	outcomes := []ReviewOutcome{
		{Reviewer: "r1", Lens: "correctness", Model: piDecisionModel, Verdict: "REVISE", Findings: []ReviewFinding{b1}},
		{Reviewer: "r2", Lens: "security", Model: piWorkModel, Verdict: "REVISE", Findings: []ReviewFinding{b2}},
	}
	out, _, _, _ := runReviewReconcile(r, outcomes, []ReviewFinding{b1, b2})
	if out != Fail {
		t.Fatalf("runReviewReconcile out = %v, want Fail", out)
	}
	gotBytes, err := os.ReadFile(captured)
	if err != nil {
		t.Fatalf("read captured prompt: %v", err)
	}
	got := string(gotBytes)
	const preamble = "Reconcile conflicting REVISE blocker findings from the review panel."
	const slotStart = "--- untrusted slot: findings (cap 20000) ---"
	const slotEnd = "--- end untrusted slot: findings ---"
	idxPreamble := strings.Index(got, preamble)
	idxStart := strings.Index(got, slotStart)
	idxEnd := strings.Index(got, slotEnd)
	if !(idxPreamble >= 0 && idxPreamble < idxStart && idxStart < idxEnd) {
		t.Fatalf("expected preamble before untrusted findings slot:\n%s", got)
	}
	slotBody := got[idxStart:idxEnd]
	if !strings.Contains(slotBody, "use mutex") || !strings.Contains(slotBody, "use channel") {
		t.Fatalf("expected conflicting findings inside untrusted slot:\n%s", slotBody)
	}
	if strings.Contains(got[:idxStart], "use mutex") || strings.Contains(got[:idxStart], "use channel") {
		t.Fatalf("reviewer findings leaked into trusted prefix before untrusted slot:\n%s", got[:idxStart])
	}
}
