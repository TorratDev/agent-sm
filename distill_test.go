package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPiArgsDistillHasNoBashNoWriteTools(t *testing.T) {
	args := strings.Join(piArgs(steps[Distill], piDecisionModel, "s.md", "p.md"), " ")
	if !strings.Contains(args, "--tools read,grep,find,ls ") {
		t.Fatalf("distill tools mismatch: %s", args)
	}
	for _, forbidden := range []string{"bash", "edit", "write"} {
		if strings.Contains(args, forbidden) {
			t.Fatalf("distill args must not include %q: %s", forbidden, args)
		}
	}
}

func TestDistillScratchSpecDoesNotMountRawScratch(t *testing.T) {
	r := testRun(t, defaultProfile("pi"), &Ctx{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 12}, "")
	sm, err := r.scratchSpec(Distill)
	if err != nil {
		t.Fatalf("scratchSpec(Distill): %v", err)
	}
	if sm != (ScratchMount{}) {
		t.Fatalf("scratchSpec(Distill) = %+v, want empty ScratchMount", sm)
	}
}

func TestPrepareDistillBundleExcludesTranscriptsAndSecrets(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, true)
	scratch := t.TempDir()
	writeFile(t, filepath.Join(scratch, "session.md"), "# Session\n", 0o600)
	writeFile(t, filepath.Join(scratch, "annotations.json"), `{"annotations":[]}`, 0o600)
	if err := os.MkdirAll(filepath.Join(scratch, "transcripts", "pi-plan-001"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(scratch, "transcripts", "pi-plan-001", "stdout.log"), "RAW_TRANSCRIPT_SECRET", 0o600)
	writeFile(t, filepath.Join(scratch, "auth.json"), `{"token":"HOST_SECRET"}`, 0o600)
	writeFile(t, filepath.Join(scratch, "artifacts", "diff.patch"), "+added line\n", 0o600)

	r := testRun(t, defaultProfile("pi"), &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 15, CommitSHA: "abcdef1234567"}, "")
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.DiffArtifact = "artifacts/diff.patch"
	})

	bundle := t.TempDir()
	evCtx, err := prepareDistillBundle(r, scratch, bundle, fgDir)
	if err != nil {
		t.Fatalf("prepareDistillBundle: %v", err)
	}
	for _, want := range []string{"session.md", "annotations.json", "diff.patch"} {
		if _, err := os.Stat(filepath.Join(bundle, want)); err != nil {
			t.Fatalf("bundle missing %s: %v", want, err)
		}
		if !evCtx.ValidFiles[want] {
			t.Fatalf("evidence context missing file %s", want)
		}
	}
	for _, excluded := range []string{"transcripts", "auth.json", "events.jsonl"} {
		if _, err := os.Stat(filepath.Join(bundle, excluded)); !os.IsNotExist(err) {
			t.Fatalf("bundle must exclude %s", excluded)
		}
	}
}

func TestValidateDistillResultRules(t *testing.T) {
	ctx := DistillEvidenceContext{
		ValidRunRefs: map[string]bool{"issue-105": true, "current": true},
		ValidCommits: []string{"abcdef1234567890"},
		ValidFiles:   map[string]bool{"session.md": true, "field_guide.go": true},
	}

	valid := &DistillResult{
		Status: "proposals",
		Proposals: []RuleProposal{{
			ID:           "p1",
			Target:       "rules/go-tests.md",
			Action:       "add",
			Rationale:    "Use -count=1",
			Evidence:     []string{"run:issue-105", "commit:abcdef1", "file:session.md"},
			ProposedText: "Always pass -count=1.",
		}},
	}
	if err := validateDistillResult(valid, ctx); err != nil {
		t.Fatalf("expected valid proposal to pass, got %v", err)
	}

	// Unsafe targets
	for _, badTarget := range []string{"/etc/passwd", "../evil.md", "rules/../init.md", "init.md", "rules/bad.txt", `rules\win.md`, ""} {
		bad := *valid
		p := valid.Proposals[0]
		p.Target = badTarget
		bad.Proposals = []RuleProposal{p}
		if err := validateDistillResult(&bad, ctx); err == nil {
			t.Fatalf("expected unsafe target %q to be rejected", badTarget)
		}
	}

	// Missing or unverifiable evidence
	for _, badEv := range [][]string{nil, {"run:unknown-999"}, {"commit:0000000"}, {"file:nonexistent.go"}, {"badprefix:foo"}} {
		bad := *valid
		p := valid.Proposals[0]
		p.Evidence = badEv
		bad.Proposals = []RuleProposal{p}
		if err := validateDistillResult(&bad, ctx); err == nil {
			t.Fatalf("expected bad evidence %v to be rejected", badEv)
		}
	}

	// Proposal count cap
	overCap := &DistillResult{Status: "proposals"}
	for i := 0; i < maxDistillProposals+1; i++ {
		p := valid.Proposals[0]
		p.ID = string(rune('a' + i))
		p.Target = "rules/r" + p.ID + ".md"
		overCap.Proposals = append(overCap.Proposals, p)
	}
	if err := validateDistillResult(overCap, ctx); err == nil {
		t.Fatal("expected over-cap proposals to be rejected")
	}

	// Duplicate/contradictory targets
	dupTarget := &DistillResult{
		Status: "proposals",
		Proposals: []RuleProposal{
			{ID: "p1", Target: "rules/same.md", Action: "update", Rationale: "r1", Evidence: []string{"file:session.md"}, ProposedText: "a"},
			{ID: "p2", Target: "rules/same.md", Action: "remove", Rationale: "r2", Evidence: []string{"file:session.md"}},
		},
	}
	if err := validateDistillResult(dupTarget, ctx); err == nil {
		t.Fatal("expected duplicate/contradictory target proposals to be rejected")
	}
}

func TestWriteDistillProposalQuarantineAndApply(t *testing.T) {
	_, _ = setupExternalFieldGuide(t, false)
	fgDir := initTestGitRepo(t)
	writeFile(t, filepath.Join(fgDir, "init.md"), "# Index\n", 0o644)
	if err := os.MkdirAll(filepath.Join(fgDir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fgDir, "rules", "existing.md"), "old rule\n", 0o644)
	if out, err := gitOutput(fgDir, "add", "."); err != nil {
		t.Fatalf("git add: %s: %v", out, err)
	}
	if out, err := gitOutput(fgDir, "commit", "-m", "initial field guide"); err != nil {
		t.Fatalf("git commit: %s: %v", out, err)
	}

	scratch := t.TempDir()
	res := &DistillResult{
		Status: "proposals",
		Proposals: []RuleProposal{
			{
				ID:           "p1",
				Target:       "rules/new.md",
				Action:       "add",
				Rationale:    "New rule",
				Evidence:     []string{"file:session.md"},
				ProposedText: "# New Rule\nDo X.",
			},
			{
				ID:           "p2",
				Target:       "rules/existing.md",
				Action:       "update",
				Rationale:    "Update rule",
				Evidence:     []string{"file:session.md"},
				ProposedText: "new rule",
			},
		},
	}

	jsonPath, mdPath, err := writeDistillProposal(scratch, res, fgDir, time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("writeDistillProposal: %v", err)
	}
	if !strings.Contains(jsonPath, "field-guide-proposals") {
		t.Fatalf("expected quarantine path, got %s", jsonPath)
	}
	if _, err := os.Stat(mdPath); err != nil {
		t.Fatalf("missing preview md: %v", err)
	}
	// Field guide must not be modified before approval.
	if _, err := os.Stat(filepath.Join(fgDir, "rules", "new.md")); !os.IsNotExist(err) {
		t.Fatal("quarantine write must not modify field_guide_dir")
	}

	// Refuses without approval.
	if err := applyDistillProposal(jsonPath, fgDir, false, func(string) bool { return false }); err == nil {
		t.Fatal("expected applyDistillProposal to refuse without approval")
	}
	if _, err := os.Stat(filepath.Join(fgDir, "rules", "new.md")); !os.IsNotExist(err) {
		t.Fatal("unapproved apply modified field_guide_dir")
	}

	// Approved apply updates files and commits in field_guide_dir.
	if err := applyDistillProposal(jsonPath, fgDir, true, nil); err != nil {
		t.Fatalf("applyDistillProposal approved: %v", err)
	}
	gotNew, err := os.ReadFile(filepath.Join(fgDir, "rules", "new.md"))
	if err != nil || string(gotNew) != "# New Rule\nDo X.\n" {
		t.Fatalf("rules/new.md = %q, err=%v", string(gotNew), err)
	}
	gotExisting, err := os.ReadFile(filepath.Join(fgDir, "rules", "existing.md"))
	if err != nil || string(gotExisting) != "new rule\n" {
		t.Fatalf("rules/existing.md = %q, err=%v", string(gotExisting), err)
	}
	logOut, err := gitOutput(fgDir, "log", "-1", "--pretty=%s")
	if err != nil || !strings.Contains(logOut, "field-guide: apply distill proposal") {
		t.Fatalf("expected git commit in field_guide_dir, got %q (err=%v)", logOut, err)
	}
}
