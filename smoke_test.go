package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Live check of agent(): one real, cheap call that reads a file, so the activity feed has
// something to show. Run with SM_SMOKE=1 go test -run Smoke -v
func TestSmokeAgent(t *testing.T) {
	if os.Getenv("SM_SMOKE") == "" {
		t.Skip("set SM_SMOKE=1 to spend a few cents on a real agent call")
	}
	t.Setenv("SM_STATS", t.TempDir()+"/stats.jsonl")
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	var res struct{ Verdict string }
	repo, scratch := t.TempDir(), t.TempDir()
	c := &Ctx{Repo: repo, Issue: 1, Scratch: scratch}
	table := defaultSteps()
	table[Review].Schema = `{"type":"object","properties":{"verdict":{"enum":["PASS","FAIL"]}},"required":["verdict"],"additionalProperties":false}`
	if err := os.WriteFile(filepath.Join(c.Repo, "sample.txt"), []byte("smoke"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := NewRun(RunID{Repo: repo, Issue: 1}, p, context.Background(), RunOptions{
		Ctx:        c,
		Steps:      table,
		Sandbox:    defaultSandboxConfig(),
		ScratchDir: scratch,
	})
	if err != nil {
		t.Fatal(err)
	}
	ok := agent(r, Review, "Read sample.txt in this checkout, then return verdict PASS.", &res) == Ok
	st, _ := os.ReadFile(filepath.Join(c.Scratch, "status.json"))
	t.Logf("ok=%v verdict=%q\nstatus.json:\n%s", ok, res.Verdict, st)
	if !ok {
		t.Fatal("agent returned invalid")
	}
}
