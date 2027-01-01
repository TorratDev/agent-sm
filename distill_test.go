package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPiArgsDistillHasNoBashNoWriteTools(t *testing.T) {
	args := strings.Join(piArgsFor(agentSpec{Edit: steps[Distill].Edit, Tools: steps[Distill].Tools, Model: piDecisionModel}, "s.md", "p.md"), " ")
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
	gotInit, err := os.ReadFile(filepath.Join(fgDir, "init.md"))
	if err != nil {
		t.Fatalf("read init.md: %v", err)
	}
	for _, want := range []string{
		rulesIndexStartMarker,
		"- [rules/existing.md](rules/existing.md)",
		"- [rules/new.md](rules/new.md)",
		rulesIndexEndMarker,
	} {
		if !strings.Contains(string(gotInit), want) {
			t.Fatalf("init.md missing %q:\n%s", want, string(gotInit))
		}
	}
	logOut, err := gitOutput(fgDir, "log", "-1", "--pretty=%s")
	if err != nil || !strings.Contains(logOut, "field-guide: apply distill proposal") {
		t.Fatalf("expected git commit in field_guide_dir, got %q (err=%v)", logOut, err)
	}
}

func TestValidateDistillResultRejectsGenericEvidenceOnly(t *testing.T) {
	evCtx := buildDistillEvidenceContext(nil, "", "", "")
	if evCtx.ValidRunRefs["current"] || evCtx.ValidRunRefs["session.md"] {
		t.Fatalf("buildDistillEvidenceContext must not seed generic run refs: %+v", evCtx.ValidRunRefs)
	}
	manualCtx := DistillEvidenceContext{
		ValidRunRefs: map[string]bool{"current": true, "session.md": true, "issue-1": true},
		ValidCommits: []string{"abcdef1234567"},
		ValidFiles:   map[string]bool{"session.md": true, "diff.patch": true},
	}
	for _, generic := range [][]string{
		{"file:session.md"},
		{"run:current"},
		{"run:session.md"},
		{"run:current", "file:session.md"},
	} {
		res := &DistillResult{
			Status: "proposals",
			Proposals: []RuleProposal{{
				ID:           "p1",
				Target:       "rules/generic.md",
				Action:       "add",
				Rationale:    "r",
				Evidence:     generic,
				ProposedText: "text",
			}},
		}
		if err := validateDistillResult(res, manualCtx); err == nil {
			t.Fatalf("expected generic-only evidence %v to be rejected", generic)
		}
	}
}

func TestApplyDistillProposalRejectsSymlinkEscape(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, true)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "victim.md")
	writeFile(t, outsideFile, "ORIGINAL\n", 0o600)
	if err := os.MkdirAll(filepath.Join(fgDir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(fgDir, "rules", "escape.md")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	scratch := t.TempDir()
	res := &DistillResult{
		Status: "proposals",
		Proposals: []RuleProposal{{
			ID:           "p1",
			Target:       "rules/escape.md",
			Action:       "update",
			Rationale:    "escape attempt",
			Evidence:     []string{"commit:abcdef1"},
			ProposedText: "PWNED",
		}},
	}
	diff := renderProposalDiff(fgDir, res.Proposals[0])
	if strings.Contains(diff, "ORIGINAL") {
		t.Fatalf("renderProposalDiff leaked symlink target outside fgDir: %s", diff)
	}
	jsonPath, _, err := writeDistillProposal(scratch, res, fgDir, time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("writeDistillProposal: %v", err)
	}
	if err := applyDistillProposal(jsonPath, fgDir, true, nil); err == nil {
		t.Fatal("expected applyDistillProposal to reject symlink escape target")
	}
	if b, _ := os.ReadFile(outsideFile); string(b) != "ORIGINAL\n" {
		t.Fatalf("outside file was modified: %q", string(b))
	}

	// Symlinked init.md escaping fgDir must also be rejected before mutating rules/.
	if err := os.Remove(filepath.Join(fgDir, "init.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(fgDir, "init.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resInit := &DistillResult{
		Status: "proposals",
		Proposals: []RuleProposal{{
			ID:           "p2",
			Target:       "rules/innocent.md",
			Action:       "add",
			Rationale:    "test",
			Evidence:     []string{"commit:abcdef1"},
			ProposedText: "hello",
		}},
	}
	jsonPath2, _, err := writeDistillProposal(scratch, resInit, fgDir, time.Date(2027, 1, 1, 12, 1, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("writeDistillProposal #2: %v", err)
	}
	if err := applyDistillProposal(jsonPath2, fgDir, true, nil); err == nil {
		t.Fatal("expected applyDistillProposal to reject symlinked init.md escape")
	}
	if _, err := os.Stat(filepath.Join(fgDir, "rules", "innocent.md")); !os.IsNotExist(err) {
		t.Fatal("rules/innocent.md must not be created when init.md pre-flight fails")
	}
}

func TestSyncFieldGuideRulesIndexManagedSection(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, false)
	writeFile(t, filepath.Join(fgDir, "init.md"), "# Header\n\nKeep me.\n\n"+
		rulesIndexStartMarker+"\n- stale\n"+rulesIndexEndMarker+"\n\nFooter.\n", 0o644)
	if err := os.MkdirAll(filepath.Join(fgDir, "rules", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(fgDir, "rules", "b.md"), "b\n", 0o644)
	writeFile(t, filepath.Join(fgDir, "rules", "sub", "a.md"), "a\n", 0o644)

	changed, err := syncFieldGuideRulesIndex(fgDir)
	if err != nil || !changed {
		t.Fatalf("syncFieldGuideRulesIndex #1: changed=%v err=%v", changed, err)
	}
	b, _ := os.ReadFile(filepath.Join(fgDir, "init.md"))
	got := string(b)
	for _, want := range []string{"Keep me.", "Footer.", "- [rules/b.md](rules/b.md)", "- [rules/sub/a.md](rules/sub/a.md)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("init.md missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "- stale") {
		t.Fatalf("init.md retained stale managed entry:\n%s", got)
	}
	changed2, err := syncFieldGuideRulesIndex(fgDir)
	if err != nil || changed2 {
		t.Fatalf("syncFieldGuideRulesIndex #2 expected idempotent no-op: changed=%v err=%v", changed2, err)
	}
}

func TestDistillRunHydratesRecordAndToleratesEvolvedInit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fake pi script")
	}
	_, fgDir := setupExternalFieldGuide(t, false)
	writeFile(t, filepath.Join(fgDir, "init.md"), "# Evolved Field Guide v2\n", 0o644)

	// Record an existing dir for RunID so untouched pi.go can chdir safely while ctx.json's missing Repo is cleared.
	origRepo := t.TempDir()
	deletedRepo := filepath.Join(t.TempDir(), "deleted-repo")
	scratch := t.TempDir()
	notesDir := t.TempDir()
	writeFile(t, filepath.Join(notesDir, "all.md"), "note body", 0o600)

	savedProf := defaultProfile("pi")
	savedProf.Checks = []string{"true"}
	savedProf.FieldGuideDir = fgDir
	savedProf.Transcripts = false
	savedProf.NotesDir = notesDir
	if err := saveRunProfile(scratch, savedProf); err != nil {
		t.Fatalf("saveRunProfile: %v", err)
	}
	id := RunID{Repo: origRepo, Issue: 42, Attempt: 0}
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Repo:          id.Repo,
		Issue:         42,
		CommitSHA:     "abcdef1234567",
		DiffArtifact:  "artifacts/diff.patch",
		HumanAnnotations: []HumanAnnotation{
			{ID: "h1", CreatedAt: "2027-01-01T09:00:00Z", Source: "operator", Text: "Record annotation preserved."},
		},
	}
	if err := writeJSONAtomic(filepath.Join(scratch, runRecordFile), rec, true); err != nil {
		t.Fatalf("write run.json: %v", err)
	}
	if err := writeJSONAtomic(filepath.Join(scratch, "ctx.json"), &Ctx{Repo: deletedRepo, Issue: 42, Title: "Test"}, true); err != nil {
		t.Fatalf("write ctx.json: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(scratch, "artifacts", "diff.patch"), "+important patch\n", 0o600)
	// Stale manifest with mismatched hash must not block distillRun.
	writeFile(t, filepath.Join(scratch, "manifest.json"), `{"version":1,"manifest_hash":"sha256:stale","field_guide_digest":"sha256:old"}`, 0o600)

	cost := 0.01
	outJSON := `{"status":"proposals","proposals":[{"id":"p1","target":"rules/test.md","action":"add","rationale":"from diff","evidence":["commit:abcdef1","file:diff.patch"],"proposed_text":"Check record."}]}`
	stream := piOutput(t, outJSON, &cost)
	binDir := t.TempDir()
	capture := filepath.Join(t.TempDir(), "captured-prompt.txt")
	captureSession := filepath.Join(t.TempDir(), "captured-session.md")
	captureDiff := filepath.Join(t.TempDir(), "captured-diff.patch")
	streamFile := filepath.Join(t.TempDir(), "pi-stream.jsonl")
	writeFile(t, streamFile, stream, 0o600)

	fakePi := filepath.Join(binDir, "pi")
	script := "#!/bin/sh\n" +
		"last=\"\"\nfor a in \"$@\"; do last=\"$a\"; done\n" +
		"p=\"${last#@}\"\n" +
		"d=\"$(dirname \"$p\")\"\n" +
		"cp \"$p\" \"" + capture + "\"\n" +
		"cp \"$d/session.md\" \"" + captureSession + "\"\n" +
		"cp \"$d/diff.patch\" \"" + captureDiff + "\"\n" +
		"cat \"" + streamFile + "\"\n"
	writeFile(t, fakePi, script, 0o755)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Caller profile intentionally leaves FieldGuideDir empty and Transcripts true; saved profile supplies both.
	callerProf := defaultProfile("pi")
	callerProf.Transcripts = true
	res, jsonPath, _, err := distillRun(context.Background(), scratch, "", callerProf, SandboxConfig{Off: true})
	if err != nil {
		t.Fatalf("distillRun: %v", err)
	}
	if res.Status != "proposals" || len(res.Proposals) != 1 || jsonPath == "" {
		t.Fatalf("unexpected distillRun result: %+v json=%q", res, jsonPath)
	}
	if promptBytes, err := os.ReadFile(capture); err != nil || !strings.Contains(string(promptBytes), fgDir) {
		t.Fatalf("expected sb.Off preamble to contain host fgDir %q, got err=%v %q", fgDir, err, string(promptBytes))
	}
	if sessBytes, err := os.ReadFile(captureSession); err != nil || !strings.Contains(string(sessBytes), "Record annotation preserved.") || !strings.Contains(string(sessBytes), "**Repo**: unknown") {
		t.Fatalf("expected hydrated HumanAnnotation and cleared deleted repo in session.md, got err=%v %q", err, string(sessBytes))
	}
	if diffBytes, err := os.ReadFile(captureDiff); err != nil || !strings.Contains(string(diffBytes), "+important patch") {
		t.Fatalf("expected diff.patch in distill bundle, got err=%v %q", err, string(diffBytes))
	}
	if _, err := os.Stat(filepath.Join(scratch, "transcripts")); !os.IsNotExist(err) {
		t.Fatalf("expected saved Transcripts=false to be inherited, but transcripts/ exists: %v", err)
	}
}
