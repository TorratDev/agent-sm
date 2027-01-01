package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newBranchCheckRepo(t *testing.T, issue int, branch string) string {
	t.Helper()
	repo := newCheckRepo(t, map[string]string{"allowed.txt": "base\n"})
	testGit(t, repo, "checkout", "-qb", branch)
	return repo
}

func TestCheckPinsHeadBranchAndCandidateTree(t *testing.T) {
	// Case 1: fake host check mutates HEAD/worktree -> check fails, pins cleared.
	repo := newBranchCheckRepo(t, 5, "sm/issue-5")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "candidate\n", 0o644)
	p := defaultProfile("pi")
	p.Checks = []string{"git commit --allow-empty -qm mutated"}
	c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 5, Branch: "sm/issue-5", Files: []string{"allowed.txt"}}
	r := testRun(t, p, c, "")
	if got := check(r); got != Fail || !strings.Contains(c.Feedback, "HEAD or branch") {
		t.Fatalf("HEAD-mutating check = %v, Feedback=%q", got, c.Feedback)
	}
	if r.Record.CandidateTree != "" || r.Record.ReviewedTree != "" {
		t.Fatalf("pins not cleared on check failure: %+v", r.Record)
	}

	// Case 2: passing check pins CandidateTree and DiffHash, ReviewedTree stays empty.
	repo2 := newBranchCheckRepo(t, 6, "sm/issue-6")
	writeFile(t, filepath.Join(repo2, "allowed.txt"), "candidate2\n", 0o644)
	p2 := defaultProfile("pi")
	p2.Checks = []string{"true"}
	c2 := &Ctx{Repo: repo2, Scratch: t.TempDir(), Issue: 6, Branch: "sm/issue-6", Files: []string{"allowed.txt"}}
	r2 := testRun(t, p2, c2, "")
	if got := check(r2); got != Pass {
		t.Fatalf("passing check = %v, Feedback=%q", got, c2.Feedback)
	}
	wantTree := testGit(t, repo2, "write-tree")
	if r2.Record.CandidateTree != wantTree || r2.Record.ReviewedTree != "" || r2.Record.DiffHash == "" {
		t.Fatalf("unexpected pins after check: %+v (want tree %s)", r2.Record, wantTree)
	}
}

func TestCheckLargeDiffWritesReadOnlyArtifact(t *testing.T) {
	repo := newBranchCheckRepo(t, 8, "sm/issue-8")
	large := strings.Repeat("line of code for large diff testing\n", 2500) // > 60 KB
	writeFile(t, filepath.Join(repo, "allowed.txt"), large, 0o644)
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	scratch := t.TempDir()
	c := &Ctx{Repo: repo, Scratch: scratch, Issue: 8, Branch: "sm/issue-8", Files: []string{"allowed.txt"}}
	r := testRun(t, p, c, "")
	r.Sandbox = SandboxConfig{Mode: "podman", Off: false}
	if got := check(r); got != Pass {
		t.Fatalf("large diff check = %v, Feedback=%q", got, c.Feedback)
	}
	if r.Record.DiffArtifact == "" || r.Record.DiffHash == "" {
		t.Fatalf("missing diff artifact metadata: %+v", r.Record)
	}
	if !strings.Contains(c.Diff, "/scratch/"+r.Record.DiffArtifact) || strings.Contains(c.Diff, "verify its SHA-256") {
		t.Fatalf("c.Diff missing visible path or kept redundant SHA-256 verification text: %s", c.Diff)
	}
	if err := verifyDiffArtifact(scratch, r.Record.DiffArtifact, r.Record.DiffHash); err != nil {
		t.Fatalf("verifyDiffArtifact: %v", err)
	}
	// Artifact file must be read-only (0444).
	artPath := filepath.Join(scratch, filepath.FromSlash(r.Record.DiffArtifact))
	fi, err := os.Stat(artPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("diff artifact is writable: mode=%v", fi.Mode().Perm())
	}
}

func TestReviewRequiresUnchangedCandidateTree(t *testing.T) {
	repo := newBranchCheckRepo(t, 9, "sm/issue-9")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "v1\n", 0o644)
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	scratch := t.TempDir()
	c := &Ctx{Repo: repo, Scratch: scratch, Issue: 9, Branch: "sm/issue-9", Files: []string{"allowed.txt"}}
	r := testRun(t, p, c, filepath.Join(scratch, "stats.jsonl"))
	if got := check(r); got != Pass {
		t.Fatalf("check = %v: %s", got, c.Feedback)
	}

	bin := t.TempDir()
	cost := 0.05
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"verdict":"PASS","reasons":["ok"]}`, &cost))

	// Mutate staged tree before review PASS -> review must fail and not set ReviewedTree.
	writeFile(t, filepath.Join(repo, "allowed.txt"), "tampered\n", 0o644)
	testGit(t, repo, "add", "allowed.txt")
	if got := review(r); got != Fail {
		t.Fatalf("review after tree mutation = %v, want fail", got)
	}
	if r.Record.ReviewedTree != "" || r.Record.CandidateTree != "" {
		t.Fatalf("pins should be cleared on mismatch: %+v", r.Record)
	}

	// Normal check -> review PASS sets ReviewedTree == CandidateTree.
	if got := check(r); got != Pass {
		t.Fatalf("re-check = %v: %s", got, c.Feedback)
	}
	if got := review(r); got != Pass {
		t.Fatalf("review = %v: %s", got, c.Feedback)
	}
	if r.Record.ReviewedTree == "" || r.Record.ReviewedTree != r.Record.CandidateTree {
		t.Fatalf("ReviewedTree (%q) != CandidateTree (%q)", r.Record.ReviewedTree, r.Record.CandidateTree)
	}
}

func TestPublishRejectsTreeMismatchBeforeCommitOrPush(t *testing.T) {
	remote := t.TempDir()
	testGit(t, remote, "init", "--bare", "-q")
	repo := newBranchCheckRepo(t, 10, "sm/issue-10")
	testGit(t, repo, "remote", "add", "origin", remote)
	testGit(t, repo, "push", "-q", "-u", "origin", "main")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "good\n", 0o644)

	p := defaultProfile("pi")
	p.Base = "origin/main"
	p.Checks = []string{"true"}
	scratch := t.TempDir()
	c := &Ctx{Repo: repo, Scratch: scratch, Issue: 10, Title: "t", Branch: "sm/issue-10", Base: "origin/main", Level: levelPR, Files: []string{"allowed.txt"}}
	r := testRun(t, p, c, "")
	if got := check(r); got != Pass {
		t.Fatalf("check = %v: %s", got, c.Feedback)
	}
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.ReviewedTree = rec.CandidateTree
	})

	// Tamper with staged content before publish -> publish must fail without committing or pushing.
	headBefore := testGit(t, repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "tampered\n", 0o644)
	testGit(t, repo, "add", "allowed.txt")
	ghCalls := filepath.Join(t.TempDir(), "gh.log")
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho \"$*\" >> \""+ghCalls+"\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if got := publish(r); got != Fail {
		t.Fatalf("publish with mismatched tree = %v, want fail", got)
	}
	if headAfter := testGit(t, repo, "rev-parse", "HEAD"); headAfter != headBefore {
		t.Fatalf("publish committed despite mismatch: %s -> %s", headBefore, headAfter)
	}
	if b, _ := os.ReadFile(ghCalls); strings.Contains(string(b), "pr create") {
		t.Fatalf("publish called gh pr create despite mismatch: %s", b)
	}
}

func TestPublishRebaseTreeChangeReturnsReReview(t *testing.T) {
	remote := t.TempDir()
	testGit(t, remote, "init", "--bare", "-q")
	seed := newCheckRepo(t, map[string]string{"allowed.txt": "base\n", "other.txt": "v1\n"})
	testGit(t, seed, "remote", "add", "origin", remote)
	testGit(t, seed, "push", "-q", "-u", "origin", "main")
	testGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")

	repo := t.TempDir()
	testGit(t, filepath.Dir(repo), "clone", "-q", remote, repo)
	testGit(t, repo, "config", "user.name", "test")
	testGit(t, repo, "config", "user.email", "test@example.com")
	testGit(t, repo, "checkout", "-qb", "sm/issue-11")
	writeFile(t, filepath.Join(repo, "allowed.txt"), "feature\n", 0o644)

	p := defaultProfile("pi")
	p.Base = "origin/main"
	p.Checks = []string{"true"}
	scratch := t.TempDir()
	c := &Ctx{Repo: repo, Scratch: scratch, Issue: 11, Title: "t", Branch: "sm/issue-11", Base: "origin/main", Level: levelPR, Files: []string{"allowed.txt"}}
	r := testRun(t, p, c, "")
	if got := check(r); got != Pass {
		t.Fatalf("check = %v: %s", got, c.Feedback)
	}
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.ReviewedTree = rec.CandidateTree
	})

	// Advance origin/main on a different file so rebase succeeds cleanly and changes HEAD^{tree}.
	testGit(t, seed, "checkout", "-q", "main")
	writeFile(t, filepath.Join(seed, "other.txt"), "v2\n", 0o644)
	testGit(t, seed, "add", "other.txt")
	testGit(t, seed, "commit", "-qm", "advance main")
	testGit(t, seed, "push", "-q", "origin", "main")

	bin := t.TempDir()
	ghCalls := filepath.Join(t.TempDir(), "gh.log")
	writeFile(t, filepath.Join(bin, "gh"), `#!/bin/sh
echo "$*" >> "`+ghCalls+`"
case "$1 $2" in
  "issue view") echo '{"state":"OPEN"}' ;;
  "pr list") echo '[]' ;;
  "pr create") echo 'https://github.com/example/repo/pull/99' ;;
esac
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if got := publish(r); got != ReReview {
		t.Fatalf("publish after rebase tree change = %v, want re-review", got)
	}
	if b, _ := os.ReadFile(ghCalls); strings.Contains(string(b), "pr create") {
		t.Fatalf("publish created PR before re-review: %s", b)
	}
	if n := next(Publish, ReReview, [numStates]int{}); n.State != Check {
		t.Fatalf("next(Publish, ReReview) = %+v, want Check", n)
	}
	// Now re-check, re-review (set ReviewedTree), and publish again -> Ok + commit SHA recorded.
	if got := check(r); got != Pass {
		t.Fatalf("re-check = %v: %s", got, c.Feedback)
	}
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.ReviewedTree = rec.CandidateTree
	})
	if got := publish(r); got != Ok {
		t.Fatalf("second publish = %v, want ok", got)
	}
	headSHA := testGit(t, repo, "rev-parse", "HEAD")
	if r.Record.PRHead != headSHA {
		t.Fatalf("PRHead = %q, want %q", r.Record.PRHead, headSHA)
	}
	ev, _ := os.ReadFile(filepath.Join(scratch, "events.jsonl"))
	if !strings.Contains(string(ev), headSHA) {
		t.Fatalf("events missing final commit SHA %s:\n%s", headSHA, ev)
	}
}

func TestReconcileFollowUpsRetainsFailures(t *testing.T) {
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		script := "@echo off\r\nif \"%1\"==\"issue\" if \"%2\"==\"close\" if \"%3\"==\"100\" exit /b 1\r\nexit /b 0\r\n"
		writeFile(t, filepath.Join(binDir, "gh.cmd"), script, 0o755)
	} else {
		script := "#!/bin/sh\nif [ \"$1\" = \"issue\" ] && [ \"$2\" = \"close\" ] && [ \"$3\" = \"100\" ]; then\n  exit 1\nfi\nexit 0\n"
		writeFile(t, filepath.Join(binDir, "gh"), script, 0o755)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	c := &Ctx{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 12, Partial: false}
	r := testRun(t, p, c, "")
	_ = r.UpdateRecord(func(rec *RunRecord) {
		rec.FollowUps = []string{
			"https://github.com/example/repo/issues/99",
			"https://github.com/example/repo/issues/100",
		}
	})

	reconcileFollowUps(r, "12", "abcdef1234567890")
	if len(r.Record.FollowUps) != 1 || r.Record.FollowUps[0] != "https://github.com/example/repo/issues/100" {
		t.Fatalf("expected failed follow-up 100 to be retained, got %+v", r.Record.FollowUps)
	}
	reconciled, _ := r.Record.Annotations["reconciled_follow_ups"].([]string)
	if len(reconciled) != 1 || reconciled[0] != "https://github.com/example/repo/issues/99" {
		t.Fatalf("expected 99 recorded as reconciled, got %#v", r.Record.Annotations["reconciled_follow_ups"])
	}
}

func TestFileDiagnosisValidationAndPrivateMode(t *testing.T) {
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		script := "@echo off\r\necho https://github.com/example/repo/issues/55\r\n"
		writeFile(t, filepath.Join(binDir, "gh.cmd"), script, 0o755)
	} else {
		script := "#!/bin/sh\nif [ \"$1\" = \"issue\" ] && [ \"$2\" = \"list\" ]; then\n  echo '[]'\n  exit 0\nfi\necho 'https://github.com/example/repo/issues/55'\n"
		writeFile(t, filepath.Join(binDir, "gh"), script, 0o755)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	repo := t.TempDir()

	invalidCases := []struct {
		name string
		data string
	}{
		{"bad kind", `{"exit":"errored","kind":"other","title":"t","body":"b"}`},
		{"empty title", `{"exit":"errored","kind":"bug","title":"  ","body":"b"}`},
		{"oversized title", `{"exit":"errored","kind":"bug","title":"` + strings.Repeat("a", maxDiagnosisTitleBytes+1) + `","body":"b"}`},
		{"empty body", `{"exit":"errored","kind":"bug","title":"t","body":""}`},
		{"oversized body", `{"exit":"errored","kind":"bug","title":"t","body":"` + strings.Repeat("b", maxDiagnosisBodyBytes+1) + `"}`},
		{"oversized cause", `{"exit":"errored","kind":"bug","title":"t","body":"b","cause":"` + strings.Repeat("c", maxDiagnosisCauseBytes+1) + `"}`},
		{"oversized fix", `{"exit":"errored","kind":"bug","title":"t","body":"b","fix":"` + strings.Repeat("f", maxDiagnosisFixBytes+1) + `"}`},
	}
	for _, tc := range invalidCases {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "diagnosis.json"), tc.data, 0o600)
		if _, err := fileDiagnosis(context.Background(), p, dir, repo, 5); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}

	// Valid diagnosis without cause/fix succeeds and writes diagnosis.json with private permissions.
	dir := t.TempDir()
	diagPath := filepath.Join(dir, "diagnosis.json")
	writeFile(t, diagPath, `{"exit":"errored","kind":"bug","title":"broken build","body":"details"}`, 0o644)
	url, err := fileDiagnosis(context.Background(), p, dir, repo, 5)
	if err != nil || url != "https://github.com/example/repo/issues/55" {
		t.Fatalf("valid fileDiagnosis = (%q, %v)", url, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(diagPath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != privateFileMode {
			t.Fatalf("diagnosis.json mode = %v, want %v", fi.Mode().Perm(), privateFileMode)
		}
	}
}
