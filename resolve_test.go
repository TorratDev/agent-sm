package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A rebase conflict goes to the resolve agent; its merge is staged and the rebase finishes.
func TestResolveConflictsFinishesRebase(t *testing.T) {
	useProfile(t, defaultProfile("pi"))
	repo, bin := t.TempDir(), t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	doc := filepath.Join(repo, "doc.md")
	run("init", "-q", "-b", "main")
	writeFile(t, doc, "base\n", 0o644)
	run("add", ".")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "work")
	writeFile(t, doc, "work\n", 0o644)
	run("commit", "-qam", "work")
	run("checkout", "-q", "main")
	writeFile(t, doc, "main\n", 0o644)
	run("commit", "-qam", "main")
	run("checkout", "-q", "work")
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@t", "rebase", "main")
	cmd.Dir = repo
	if cmd.Run() == nil {
		t.Fatal("setup: the rebase did not conflict")
	}
	// The fake agent merges both sides by hand, as the prompt asks.
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf 'main\\nwork\\n' > doc.md\n"+
		`echo '{"type":"turn_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\\"status\\":\\"resolved\\",\\"summary\\":\\"kept both\\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_tokens":0,"cache_read_tokens":0,"cost":{"total":0.01}}}}'`+"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Title: "t"}
	runObj := testRun(t, defaultProfile("pi"), c, filepath.Join(c.Scratch, "stats.jsonl"))
	if !resolveConflicts(runObj) {
		t.Fatal("resolveConflicts = false")
	}
	if b, _ := os.ReadFile(doc); string(b) != "main\nwork\n" {
		t.Fatalf("doc.md = %q", b)
	}
	if out, _ := runObj.Sh(repo, "git", "status"); strings.Contains(out, "rebase in progress") {
		t.Fatalf("rebase still in progress:\n%s", out)
	}

	// An agent that leaves markers is refused, so publish aborts instead of committing them.
	run("checkout", "-qb", "work2", "HEAD~1")
	writeFile(t, doc, "other\n", 0o644)
	run("commit", "-qam", "other")
	cmd = exec.Command("git", "rebase", "work")
	cmd.Dir = repo
	if cmd.Run() == nil {
		t.Fatal("setup: the second rebase did not conflict")
	}
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\n"+
		`echo '{"type":"turn_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\\"status\\":\\"resolved\\",\\"summary\\":\\"done\\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_tokens":0,"cache_read_tokens":0,"cost":{"total":0.01}}}}'`+"\n", 0o755)
	if resolveConflicts(runObj) {
		t.Fatal("conflict markers were accepted")
	}
}

// markerConflictRepo creates a repo stopped in a rebase conflict on doc.md.
func markerConflictRepo(t *testing.T) (repo, doc string) {
	t.Helper()
	repo = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	doc = filepath.Join(repo, "doc.md")
	run("init", "-q", "-b", "main")
	writeFile(t, doc, "base\n", 0o644)
	run("add", ".")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "work")
	writeFile(t, doc, "work\n", 0o644)
	run("commit", "-qam", "work")
	run("checkout", "-q", "main")
	writeFile(t, doc, "main\n", 0o644)
	run("commit", "-qam", "main")
	run("checkout", "-q", "work")
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@t", "rebase", "main")
	cmd.Dir = repo
	if cmd.Run() == nil {
		t.Fatal("setup: the rebase did not conflict")
	}
	return repo, doc
}

func TestResolveRejectsDiff3AndSeparatorMarkers(t *testing.T) {
	for _, marker := range []string{"=======\n", "||||||| base\n"} {
		repo, doc := markerConflictRepo(t)
		bin := t.TempDir()
		writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf '"+marker+`' > doc.md
echo '{"type":"turn_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\\"status\\":\\"resolved\\",\\"summary\\":\\"left marker\\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_tokens":0,"cache_read_tokens":0,"cost":{"total":0.01}}}}'
`, 0o755)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Title: "t"}
		runObj := testRun(t, defaultProfile("pi"), c, filepath.Join(c.Scratch, "stats.jsonl"))
		if resolveConflicts(runObj) {
			t.Fatalf("marker %q was accepted", marker)
		}
		if b, _ := os.ReadFile(doc); !strings.Contains(string(b), strings.TrimSpace(marker)) {
			t.Fatalf("doc.md = %q", b)
		}
	}
}

func TestResolveEnforcesConflictedFileScope(t *testing.T) {
	repo, _ := markerConflictRepo(t)
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf 'main\\nwork\\n' > doc.md\nprintf 'outside\\n' > outside.txt\n"+
		`echo '{"type":"turn_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\\"status\\":\\"resolved\\",\\"summary\\":\\"edited outside\\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_tokens":0,"cache_read_tokens":0,"cost":{"total":0.01}}}}'`+"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Title: "t"}
	runObj := testRun(t, defaultProfile("pi"), c, filepath.Join(c.Scratch, "stats.jsonl"))
	if resolveConflicts(runObj) {
		t.Fatal("resolver edit outside the conflicted files was accepted")
	}
	if _, err := os.Stat(filepath.Join(repo, "outside.txt")); err != nil {
		t.Fatal("resolver's outside file disappeared before caller could handle it")
	}
	ev, _ := os.ReadFile(filepath.Join(c.Scratch, "events.jsonl"))
	if !strings.Contains(string(ev), "resolver edited files outside") {
		t.Fatalf("outside edit not reported: %s", ev)
	}
}

func TestResolveHonorsRunBudgetBeforeSpawning(t *testing.T) {
	repo, _ := markerConflictRepo(t)
	c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Title: "t", RunBudget: 1, Cost: 1}
	p := defaultProfile("pi")
	p.RunLimit = 1
	runObj := testRun(t, p, c, filepath.Join(c.Scratch, "stats.jsonl"))
	if resolveConflicts(runObj) {
		t.Fatal("over-budget resolveConflicts returned true")
	}
	ev, _ := os.ReadFile(filepath.Join(c.Scratch, "events.jsonl"))
	if !strings.Contains(string(ev), "run budget reached") {
		t.Fatalf("resolve budget gate not reported: %s", ev)
	}
}
