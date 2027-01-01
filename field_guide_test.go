package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func setupExternalFieldGuide(t *testing.T, withInit bool) (home, fgDir string) {
	t.Helper()
	// On Windows t.TempDir() is under %USERPROFILE%, so isolate HOME/USERPROFILE to a separate temp dir.
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	fgDir = t.TempDir()
	if withInit {
		writeFile(t, filepath.Join(fgDir, "init.md"), "# Field Guide Index\n- rules/go.md\n", 0o644)
	}
	return home, fgDir
}

func TestLoadProfileFieldGuideDirFromProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	baseDir := t.TempDir()
	fgDir := filepath.Join(baseDir, "fg")
	if err := os.MkdirAll(fgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(baseDir, "profile.json")
	writeFile(t, cfgPath, `{"provider":"pi","checks":["go test ./..."],"field_guide_dir":"fg"}`, 0o600)

	p, err := loadProfile(cfgPath)
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	if p.FieldGuideDir != fgDir {
		t.Fatalf("FieldGuideDir = %q, want %q", p.FieldGuideDir, fgDir)
	}
}

func TestLoadProfileFieldGuideDirFromEnv(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, true)
	t.Setenv("SM_CHECKS", "go test ./...")
	t.Setenv("SM_FIELD_GUIDE_DIR", fgDir)

	p, err := loadProfile("")
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	if p.FieldGuideDir != fgDir {
		t.Fatalf("FieldGuideDir = %q, want %q", p.FieldGuideDir, fgDir)
	}

	t.Setenv("SM_FIELD_GUIDE_DIR", "   ")
	if _, err := loadProfile(""); err == nil {
		t.Fatal("expected error for blank SM_FIELD_GUIDE_DIR")
	}
}

func TestValidateFieldGuideDirConstraints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// Missing path
	if _, err := validateFieldGuideDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error for missing field_guide_dir")
	}
	// Regular file instead of dir
	f := filepath.Join(t.TempDir(), "not-a-dir")
	writeFile(t, f, "hi", 0o600)
	if _, err := validateFieldGuideDir(f); err == nil {
		t.Fatal("expected error for file field_guide_dir")
	}
	// Home root itself
	if _, err := validateFieldGuideDir(home); err == nil {
		t.Fatal("expected error for home root field_guide_dir")
	}
	// Subdirectory under home root
	sub := filepath.Join(home, "field-guide")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := validateFieldGuideDir(sub); err == nil {
		t.Fatal("expected error for field_guide_dir under home root")
	}
}

func TestValidateFieldGuideDirRuntimeRejectsCheckoutPath(t *testing.T) {
	_, _ = setupExternalFieldGuide(t, false)
	repo := t.TempDir()
	inside := filepath.Join(repo, "field-guide")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := validateFieldGuideDirRuntime(inside, repo); err == nil {
		t.Fatal("expected error when field_guide_dir is inside repo")
	}
}

func TestSandboxArgsMountFieldGuideReadOnly(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, true)
	realFG, err := filepath.EvalSymlinks(fgDir)
	if err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	files := t.TempDir()

	p := defaultProfile("pi")
	p.FieldGuideDir = fgDir

	bArgs, err := bwrapArgs(p, wt, files, t.TempDir(), true, ScratchMount{})
	if err != nil {
		t.Fatalf("bwrapArgs: %v", err)
	}
	bJoined := strings.Join(bArgs, "\x00")
	wantBwrap := strings.Join([]string{"--dir", fieldGuideMount, "--ro-bind", filepath.Clean(realFG), fieldGuideMount}, "\x00")
	if !strings.Contains(bJoined, wantBwrap) {
		t.Fatalf("bwrapArgs missing read-only field guide bind: %v", bArgs)
	}

	pArgs, err := podmanArgs(p, wt, files, true, ScratchMount{}, "img", "agent-sm-test", []string{"-p"})
	if err != nil {
		t.Fatalf("podmanArgs: %v", err)
	}
	wantPodman := filepath.Clean(realFG) + ":" + fieldGuideMount + ":ro"
	if !slices.Contains(pArgs, wantPodman) {
		t.Fatalf("podmanArgs missing %q: %v", wantPodman, pArgs)
	}

	// Unset omits field-guide mount
	pUnset := defaultProfile("pi")
	bUnset, err := bwrapArgs(pUnset, wt, files, t.TempDir(), false, ScratchMount{})
	if err != nil {
		t.Fatalf("bwrapArgs unset: %v", err)
	}
	if slices.Contains(bUnset, fieldGuideMount) {
		t.Fatalf("bwrapArgs unexpectedly mounted %s when unset: %v", fieldGuideMount, bUnset)
	}
}

func TestCompilePromptIncludesFieldGuidePointerOnly(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, true)
	secretRule := "SECRET_RULE_CONTENT_DO_NOT_INLINE"
	writeFile(t, filepath.Join(fgDir, "init.md"), "# Index\n"+secretRule+"\n", 0o644)

	p := defaultProfile("pi")
	p.FieldGuideDir = fgDir
	tree, err := compilePrompt(PromptInput{
		State:    Plan,
		Step:     steps[Plan],
		Profile:  p,
		Preamble: "Plan issue #1.",
	})
	if err != nil {
		t.Fatalf("compilePrompt: %v", err)
	}
	if !strings.Contains(tree.User, fieldGuideIndexMount) {
		t.Fatalf("compiled user prompt missing %s: %q", fieldGuideIndexMount, tree.User)
	}
	if strings.Contains(tree.User, secretRule) || strings.Contains(tree.System, secretRule) {
		t.Fatalf("compilePrompt inlined init.md contents instead of pointer only")
	}

	// Unset omits pointer
	pUnset := defaultProfile("pi")
	treeUnset, err := compilePrompt(PromptInput{
		State:    Plan,
		Step:     steps[Plan],
		Profile:  pUnset,
		Preamble: "Plan issue #1.",
	})
	if err != nil {
		t.Fatalf("compilePrompt unset: %v", err)
	}
	if strings.Contains(treeUnset.User, fieldGuideIndexMount) {
		t.Fatalf("compiled prompt unexpectedly included field guide pointer when unset")
	}
}

func TestWriteRunManifestRecordsFieldGuideDigest(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, false)
	initBytes := []byte("# Field Guide\n- rules/testing.md\n")
	writeFile(t, filepath.Join(fgDir, "init.md"), string(initBytes), 0o644)
	sum := sha256.Sum256(initBytes)
	wantDigest := "sha256:" + hex.EncodeToString(sum[:])

	scratch := t.TempDir()
	p := defaultProfile("pi")
	p.FieldGuideDir = fgDir
	r := testRun(t, p, &Ctx{Repo: t.TempDir(), Scratch: scratch, Issue: 42}, "")

	m, err := ensurePromptManifest(r)
	if err != nil {
		t.Fatalf("ensurePromptManifest: %v", err)
	}
	if m.FieldGuideDigest != wantDigest {
		t.Fatalf("FieldGuideDigest = %q, want %q", m.FieldGuideDigest, wantDigest)
	}
	if m.FieldGuideMount != fieldGuideIndexMount {
		t.Fatalf("FieldGuideMount = %q, want %q", m.FieldGuideMount, fieldGuideIndexMount)
	}
	if m.FieldGuidePointer != fieldGuidePointerText() {
		t.Fatalf("FieldGuidePointer = %q, want %q", m.FieldGuidePointer, fieldGuidePointerText())
	}

	// Modifying init.md on resume triggers manifest mismatch.
	writeFile(t, filepath.Join(fgDir, "init.md"), "# Mutated\n", 0o644)
	r2 := testRun(t, p, &Ctx{Repo: r.Ctx.Repo, Scratch: scratch, Issue: 42}, "")
	if _, err := ensurePromptManifest(r2); err == nil {
		t.Fatal("expected manifest mismatch when init.md changed on resume")
	}
}

func TestWriteSessionMarkdownDeterministic(t *testing.T) {
	repo := initTestGitRepo(t)
	writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n", 0o644)
	if out, err := gitOutput(repo, "add", "staged.txt"); err != nil {
		t.Fatalf("git add: %s: %v", out, err)
	}

	scratch := t.TempDir()
	writeFile(t, filepath.Join(scratch, "annotations.json"),
		`{"annotations":[{"at":"2027-01-01T10:06:00Z","author":"operator","body":"Prefer table-driven tests."}]}`, 0o600)
	writeFile(t, filepath.Join(scratch, "annotations.md"), "Extra human note.", 0o600)
	tDir := filepath.Join(scratch, "transcripts", "pi-plan-001")
	if err := os.MkdirAll(tDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tDir, "request.json"), `{}`, 0o600)
	writeFile(t, filepath.Join(tDir, "result.json"), `{"state":"plan","out":"ok"}`, 0o600)

	p := defaultProfile("pi")
	c := &Ctx{
		Repo:         repo,
		Scratch:      scratch,
		Issue:        105,
		Title:        "Field Guide",
		Branch:       "sm/issue-105",
		Base:         "origin/main",
		Objective:    "Implement field guide",
		Points:       []string{"Mount RO", "Deterministic session.md"},
		Files:        []string{"field_guide.go"},
		Verification: "go test -count=1 ./...",
		Summary:      "Implemented field guide.",
		Verdict:      "PASS",
		CommitSHA:    "deadbeef1234567",
		Rounds:       1,
	}
	r := testRun(t, p, c, "")
	writeFile(t, filepath.Join(scratch, "events.jsonl"),
		`{"t":"2027-01-01T10:00:00Z","event":"state","state":"plan","out":"ok"}`+"\n"+
			`{"t":"2027-01-01T10:05:00Z","event":"commit","commit":"abc1234567890"}`+"\n", 0o600)
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	if err := writeSessionMarkdown(r, Ready, now); err != nil {
		t.Fatalf("writeSessionMarkdown #1: %v", err)
	}
	b1, err := os.ReadFile(filepath.Join(scratch, "session.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSessionMarkdown(r, Ready, now); err != nil {
		t.Fatalf("writeSessionMarkdown #2: %v", err)
	}
	b2, err := os.ReadFile(filepath.Join(scratch, "session.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatal("writeSessionMarkdown output is not deterministic")
	}
	md := string(b1)
	for _, want := range []string{
		"# Session Summary — Issue #105",
		"## Run Metadata",
		"**Final Commit SHA**: deadbeef1234567",
		"## Git State",
		"**HEAD Tree**:",
		"**Staged Tree**:",
		"`staged.txt`",
		"## Typed Outputs",
		"Implement field guide",
		"## Human Annotations",
		"Prefer table-driven tests.",
		"Extra human note.",
		"## Transcripts",
		"`transcripts/pi-plan-001` (state=plan, out=ok, request=true, result=true)",
		"## Run Events",
		"state=plan | out=ok",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("session.md missing %q:\n%s", want, md)
		}
	}
}

func TestWriteSessionMarkdownMissingOptionalInputs(t *testing.T) {
	scratch := t.TempDir()
	r := testRun(t, defaultProfile("pi"), &Ctx{Scratch: scratch, Issue: 9}, "")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := writeSessionMarkdown(r, Errored, now); err != nil {
		t.Fatalf("writeSessionMarkdown: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(scratch, "session.md"))
	if err != nil {
		t.Fatal(err)
	}
	var got string = string(b)
	if !strings.Contains(got, "**Exit**: errored") || !strings.Contains(got, "**HEAD**: unknown") {
		t.Fatalf("unexpected session.md for missing inputs:\n%s", got)
	}
	_ = json.Valid(nil)
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
	} {
		if out, err := gitOutput(dir, args...); err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	writeFile(t, filepath.Join(dir, "README.md"), "hello\n", 0o644)
	if out, err := gitOutput(dir, "add", "README.md"); err != nil {
		t.Fatalf("git add: %s: %v", out, err)
	}
	if out, err := gitOutput(dir, "commit", "-m", "init"); err != nil {
		t.Fatalf("git commit: %s: %v", out, err)
	}
	return dir
}

func TestResolveConfinedPathAndInitDigestRejectSymlinkEscapes(t *testing.T) {
	_, fgDir := setupExternalFieldGuide(t, false)
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.md")
	writeFile(t, outsideFile, "SECRET", 0o600)

	// Valid new path under existing root.
	gotNew, err := resolveConfinedPath(fgDir, filepath.Join("rules", "new.md"))
	if err != nil {
		t.Fatalf("resolveConfinedPath new file: %v", err)
	}
	if !within(fgDir, gotNew) && !strings.HasSuffix(gotNew, filepath.Join("rules", "new.md")) {
		t.Fatalf("unexpected resolved new path: %q", gotNew)
	}

	// Reject traversal segments.
	for _, bad := range []string{"", "../outside.md", "rules/../init.md", outsideFile} {
		if _, err := resolveConfinedPath(fgDir, bad); err == nil {
			t.Fatalf("expected resolveConfinedPath(%q) to fail", bad)
		}
	}

	// Symlink escape on target file, ancestor dir, and dangling symlink.
	if err := os.MkdirAll(filepath.Join(fgDir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	initLink := filepath.Join(fgDir, "init.md")
	if err := os.Symlink(outsideFile, initLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := resolveConfinedPath(fgDir, "init.md"); err == nil {
		t.Fatal("expected symlinked init.md escape to be rejected")
	}
	if _, err := fieldGuideInitDigest(fgDir); err == nil {
		t.Fatal("expected fieldGuideInitDigest to reject symlinked init.md escape")
	}
	dirLink := filepath.Join(fgDir, "rules", "escape-dir")
	if err := os.Symlink(outside, dirLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := resolveConfinedPath(fgDir, filepath.Join("rules", "escape-dir", "new.md")); err == nil {
		t.Fatal("expected symlinked ancestor dir escape to be rejected")
	}
	dangling := filepath.Join(fgDir, "rules", "dangling.md")
	if err := os.Symlink(filepath.Join(outside, "missing.md"), dangling); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := resolveConfinedPath(fgDir, filepath.Join("rules", "dangling.md")); err == nil {
		t.Fatal("expected dangling symlink to be rejected")
	}
}

func TestFieldGuideVisiblePath(t *testing.T) {
	fgDir := "/opt/field-guide"
	if got := fieldGuideVisiblePath(fgDir, SandboxConfig{Off: true}); got != fgDir {
		t.Fatalf("sb.Off visible path = %q, want %q", got, fgDir)
	}
	if got := fieldGuideVisiblePath(fgDir, SandboxConfig{Mode: "bwrap"}); got != fieldGuideMount {
		t.Fatalf("bwrap visible path = %q, want %q", got, fieldGuideMount)
	}
	if got := fieldGuideVisiblePath(fgDir, SandboxConfig{Mode: "podman"}); got != fieldGuideMount {
		t.Fatalf("podman visible path = %q, want %q", got, fieldGuideMount)
	}
}

func TestSessionMarkdownHumanAnnotationsCapsAndDelimiters(t *testing.T) {
	scratch := t.TempDir()
	rec := &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         "test-run",
		Repo:          t.TempDir(),
		Issue:         7,
		HumanAnnotations: []HumanAnnotation{
			{ID: "h1", CreatedAt: "2027-01-01T11:00:00Z", Source: "reviewer", Text: "Always check nil record."},
		},
	}
	c := &Ctx{
		Scratch:   scratch,
		Issue:     7,
		Title:     strings.Repeat("T", maxSessionTitleBytes+200),
		Objective: strings.Repeat("O", maxSessionObjectiveBytes+200),
		Evidence:  "ev-head " + untrustedSessionEnd + " " + strings.Repeat("E", maxSessionEvidenceBytes+200),
		Summary:   strings.Repeat("S", maxSessionSummaryBytes+200),
		Verdict:   strings.Repeat("V", maxSessionVerdictBytes+200),
		Feedback:  strings.Repeat("F", maxSessionFeedbackBytes+200),
	}
	r := testRun(t, defaultProfile("pi"), c, "")
	r.Record = rec

	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	data := collectSessionData(r, Ready, now)
	md := renderSessionMarkdown(data)

	if !strings.Contains(md, "[2027-01-01T11:00:00Z] (reviewer): Always check nil record.") {
		t.Fatalf("session.md missing HumanAnnotation:\n%s", md)
	}
	if got := strings.Count(md, untrustedSessionStart); got != 4 {
		t.Fatalf("expected 4 untrusted start delimiters, got %d", got)
	}
	if got := strings.Count(md, untrustedSessionEnd); got != 4 {
		t.Fatalf("expected 4 untrusted end delimiters (with spoof neutralized), got %d", got)
	}
	if !strings.Contains(md, "--- end untrusted session data (literal) ---") {
		t.Fatalf("expected spoofed end delimiter to be neutralized")
	}
	if got := strings.Count(md, "...(truncated)"); got != 6 {
		t.Fatalf("expected all 6 capped fields to be truncated, got %d markers", got)
	}
}
