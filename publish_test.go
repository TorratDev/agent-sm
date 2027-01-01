package main

import (
	"os"
	"path/filepath"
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
	if !strings.Contains(c.Diff, "/scratch/"+r.Record.DiffArtifact) || !strings.Contains(c.Diff, r.Record.DiffHash) {
		t.Fatalf("c.Diff missing visible path or hash: %s", c.Diff)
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
