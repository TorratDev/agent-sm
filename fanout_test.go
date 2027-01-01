package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRunParallelRejectsEditAndDuplicates(t *testing.T) {
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	dir := t.TempDir()
	r, err := NewRun(RunID{Repo: dir, Issue: 1, Attempt: 0}, p, context.Background(), RunOptions{
		ScratchDir: dir,
		Sandbox:    SandboxConfig{Off: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	items := []agentWorkItem{
		{ID: "", Spec: agentSpec{State: Review, Model: piDecisionModel, Schema: reviewSchema}},
		{ID: "w1", Spec: agentSpec{State: Review, Model: piDecisionModel, Schema: reviewSchema, Edit: true}},
		{ID: "w2", Spec: agentSpec{State: Review, Model: "bad model!", Schema: reviewSchema}},
		{ID: "w2", Spec: agentSpec{State: Review, Model: piDecisionModel, Schema: reviewSchema}},
	}
	res := runParallel(r, items, 0)
	if len(res) != len(items) {
		t.Fatalf("len(results) = %d, want %d", len(res), len(items))
	}
	if res[0].Out != Invalid || res[0].Err == nil || !strings.Contains(res[0].Err.Error(), "empty work item id") {
		t.Fatalf("expected empty id Invalid, got %+v", res[0])
	}
	if res[1].ID != "w1" || res[1].Out != Invalid || res[1].Err == nil || !strings.Contains(res[1].Err.Error(), "read-only") {
		t.Fatalf("expected Edit=true Invalid, got %+v", res[1])
	}
	if res[2].ID != "w2" || res[2].Out != Invalid {
		t.Fatalf("expected bad-model Invalid, got %+v", res[2])
	}
	if res[3].ID != "w2" || res[3].Out != Invalid || res[3].Err == nil || !strings.Contains(res[3].Err.Error(), "duplicate work id") {
		t.Fatalf("expected duplicate id Invalid, got %+v", res[3])
	}
}

func TestRunParallelCancellationStopsUnstarted(t *testing.T) {
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r, err := NewRun(RunID{Repo: dir, Issue: 2, Attempt: 0}, p, ctx, RunOptions{
		ScratchDir: dir,
		Sandbox:    SandboxConfig{Off: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	items := []agentWorkItem{
		{ID: "a", Spec: agentSpec{State: Review, Name: "a", Model: piDecisionModel, Schema: reviewSchema}},
		{ID: "b", Spec: agentSpec{State: Review, Name: "b", Model: piDecisionModel, Schema: reviewSchema}},
	}
	res := runParallel(r, items, 2)
	if len(res) != 2 {
		t.Fatalf("len(res) = %d, want 2", len(res))
	}
	for i, wr := range res {
		if wr.Out != Cancelled {
			t.Fatalf("res[%d].Out = %v, want Cancelled", i, wr.Out)
		}
	}
}

func TestRunBudgetReservationConcurrent(t *testing.T) {
	b := NewBudget(1.0, 0.6)
	var wg sync.WaitGroup
	granted := make([]*Reservation, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resv, ok := b.Reserve(0.6)
			if ok {
				granted[idx] = resv
			}
		}(i)
	}
	wg.Wait()

	var count int
	var sum float64
	for _, resv := range granted {
		if resv != nil {
			count++
			sum += resv.Limit
		}
	}
	if count != 2 || sum > 1.0001 {
		t.Fatalf("expected 2 grants summing <= 1.0, got count=%d sum=%f", count, sum)
	}
	snap := b.Snapshot()
	if snap.Reserved > 1.0001 {
		t.Fatalf("reserved %f exceeds limit 1.0", snap.Reserved)
	}

	// Settle first with known cost, second with unknown -> taints budget.
	for _, resv := range granted {
		if resv != nil {
			b.Commit(resv, 0.4, true)
			break
		}
	}
	for _, resv := range granted {
		if resv != nil && resv.active {
			b.Commit(resv, 0, false)
		}
	}
	if !b.Tainted() {
		t.Fatal("expected budget to be tainted after unknown usage")
	}
	if _, ok := b.Reserve(0.1); ok {
		t.Fatal("expected reservation to fail when budget is tainted")
	}
}

func TestLogEventAndStatsConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	id := RunID{Repo: dir, Issue: 10, Attempt: 0}
	ew, err := NewEventWriter(filepath.Join(dir, "events.jsonl"), id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ew.Close()
	sw := NewStatsWriter(filepath.Join(dir, "stats.jsonl"), id)

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := ew.Emit(map[string]any{"event": "review-reviewer", "reviewer": "rev", "round": n}); err != nil {
				t.Errorf("Emit: %v", err)
			}
			if err := sw.Write(&Stats{ID: "rev", State: "review", Reviewer: "rev", Lens: "security", Round: n, Verdict: "PASS", Model: piDecisionModel}); err != nil {
				t.Errorf("Write: %v", err)
			}
		}(i)
	}
	wg.Wait()

	for _, name := range []string{"events.jsonl", "stats.jsonl"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 12 {
			t.Fatalf("%s: got %d lines, want 12", name, len(lines))
		}
		for idx, line := range lines {
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("%s line %d invalid JSON: %v", name, idx, err)
			}
		}
	}
}

func TestWorkerProgressAndTranscriptFiles(t *testing.T) {
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	dir := t.TempDir()
	r, err := NewRun(RunID{Repo: dir, Issue: 11, Attempt: 0}, p, context.Background(), RunOptions{
		ScratchDir: dir,
		Sandbox:    SandboxConfig{Off: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	spec1 := agentSpec{State: Review, Name: "rev-a", Role: "reviewer", Lens: "correctness", Model: piDecisionModel, Schema: reviewSchema, Parallel: true}
	spec2 := agentSpec{State: Review, Name: "rev-b", Role: "reviewer", Lens: "security", Model: piWorkModel, Schema: reviewSchema, Parallel: true}

	p1 := newProgress(r, spec1, "", true)
	p2 := newProgress(r, spec2, "", true)
	p1.tool("read", toolInput{FilePath: "main.go"})
	p2.tool("grep", toolInput{Pattern: "foo", Path: "."})
	p1.flush(true)
	p2.flush(true)

	for _, w := range []string{"rev-a", "rev-b"} {
		b, err := os.ReadFile(filepath.Join(dir, "status", w+".json"))
		if err != nil {
			t.Fatalf("missing status/%s.json: %v", w, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(b, &obj); err != nil {
			t.Fatalf("invalid status/%s.json: %v", w, err)
		}
		if obj["worker"] != w {
			t.Fatalf("status/%s.json worker=%v, want %s", w, obj["worker"], w)
		}
	}

	tr1, err := newTranscriptFor(r, spec1)
	if err != nil {
		t.Fatal(err)
	}
	defer tr1.finish(Ok)
	tr2, err := newTranscriptFor(r, spec2)
	if err != nil {
		t.Fatal(err)
	}
	defer tr2.finish(Ok)
	if tr1.dir == tr2.dir {
		t.Fatalf("expected unique transcript dirs, got %s", tr1.dir)
	}
	if err := tr1.request([]string{"-p"}, Review, func() {}); err != nil {
		t.Fatal(err)
	}
	reqBytes, err := os.ReadFile(filepath.Join(tr1.dir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var req map[string]any
	if err := json.Unmarshal(reqBytes, &req); err != nil {
		t.Fatal(err)
	}
	if req["worker"] != "rev-a" || req["lens"] != "correctness" || req["model"] != piDecisionModel {
		t.Fatalf("unexpected request.json metadata: %+v", req)
	}
}
