package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func piOutputTurns(t *testing.T, turns ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	writeEv := func(ev map[string]any) {
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	writeEv(map[string]any{"type": "session", "id": "sess-multi"})
	writeEv(map[string]any{"type": "agent_start"})
	for _, msg := range turns {
		writeEv(map[string]any{"type": "turn_end", "message": msg})
	}
	writeEv(map[string]any{"type": "agent_end"})
	return b.String()
}

func readLastStats(t *testing.T, path string) Stats {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := parseStatsLines(b)
	if len(lines) == 0 {
		t.Fatalf("no stats lines in %s", path)
	}
	return lines[len(lines)-1]
}

func TestPiParsesTokensTurnsCache(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	statsPath := filepath.Join(dir, "stats.jsonl")

	stream := piOutputTurns(t,
		map[string]any{
			"role":       "user",
			"stopReason": "stop",
			"usage": map[string]any{
				"input_tokens": 999, "output_tokens": 999,
				"cache_creation_tokens": 999, "cache_read_tokens": 999,
				"cost": map[string]any{"total": 9.9},
			},
		},
		map[string]any{
			"role":       "assistant",
			"stopReason": "toolUse",
			"usage": map[string]any{
				"input_tokens": 100, "output_tokens": 25,
				"cache_creation_tokens": 40, "cache_read_tokens": 60,
				"cost": map[string]any{"total": 0.12},
			},
		},
		map[string]any{
			"role":       "assistant",
			"stopReason": "stop",
			"content":    []map[string]any{{"type": "text", "text": `{"verdict":"PASS","reasons":["ok"]}`}},
			"usage": map[string]any{
				"input_tokens": 200, "output_tokens": 75,
				"cache_creation_tokens": 10, "cache_read_tokens": 140,
				"cost": map[string]any{"total": 0.18},
			},
		},
	)
	t.Setenv("SM_TEST_STDOUT", stream)

	c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1}
	runObj := testRun(t, defaultProfile("pi"), c, statsPath)
	var res struct {
		Verdict string
		Reasons []string
	}
	if got := agent(runObj, Review, "review", &res); got != Ok || res.Verdict != "PASS" {
		t.Fatalf("agent = %v, res = %+v", got, res)
	}
	st := readLastStats(t, statsPath)
	if st.Turns != 2 || st.InputTokens != 300 || st.OutputTokens != 100 || st.CacheCreation != 50 || st.CacheRead != 200 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.UsageUnknown {
		t.Fatalf("expected UsageUnknown=false, got true")
	}
	if st.CostUSD < 0.299 || st.CostUSD > 0.301 {
		t.Fatalf("CostUSD = %v, want 0.30", st.CostUSD)
	}
}

func TestPiUsageUnknownIfAnyTurnIncomplete(t *testing.T) {
	cases := []struct {
		name  string
		usage any
	}{
		{"missing_input", map[string]any{"output_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"missing_output", map[string]any{"input_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"missing_cache_create", map[string]any{"input_tokens": 5, "output_tokens": 5, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"missing_cache_read", map[string]any{"input_tokens": 5, "output_tokens": 5, "cache_creation_tokens": 1, "cost": map[string]any{"total": 0.1}}},
		{"missing_cost", map[string]any{"input_tokens": 5, "output_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2}},
		{"null_token", map[string]any{"input_tokens": nil, "output_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"negative_token", map[string]any{"input_tokens": -1, "output_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"fractional_token", map[string]any{"input_tokens": 1.5, "output_tokens": 5, "cache_creation_tokens": 1, "cache_read_tokens": 2, "cost": map[string]any{"total": 0.1}}},
		{"malformed_usage", "not-an-object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			statsPath := filepath.Join(dir, "stats.jsonl")

			stream := piOutputTurns(t,
				map[string]any{
					"role":       "assistant",
					"stopReason": "toolUse",
					"usage": map[string]any{
						"input_tokens": 10, "output_tokens": 5,
						"cache_creation_tokens": 1, "cache_read_tokens": 2,
						"cost": map[string]any{"total": 0.1},
					},
				},
				map[string]any{
					"role":       "assistant",
					"stopReason": "stop",
					"content":    []map[string]any{{"type": "text", "text": `{"verdict":"PASS","reasons":[]}`}},
					"usage":      tc.usage,
				},
			)
			t.Setenv("SM_TEST_STDOUT", stream)

			c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1}
			runObj := testRun(t, defaultProfile("pi"), c, statsPath)
			var res struct {
				Verdict string
				Reasons []string
			}
			if got := agent(runObj, Review, "review", &res); got != Ok {
				t.Fatalf("agent = %v, want Ok", got)
			}
			st := readLastStats(t, statsPath)
			if !st.UsageUnknown || c.CostUnknown == 0 {
				t.Fatalf("expected UsageUnknown=true and CostUnknown>0, got st.UsageUnknown=%v c.CostUnknown=%d", st.UsageUnknown, c.CostUnknown)
			}
			if st.Turns != 2 || st.InputTokens != 10 {
				t.Fatalf("expected Turns=2 and complete first turn InputTokens=10, got %+v", st)
			}
		})
	}
}

func TestPiZeroTokensComplete(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	statsPath := filepath.Join(dir, "stats.jsonl")

	t.Setenv("SM_TEST_STDOUT", piOutputTurns(t, map[string]any{
		"role":       "assistant",
		"stopReason": "stop",
		"content":    []map[string]any{{"type": "text", "text": `{"verdict":"PASS","reasons":[]}`}},
		"usage": map[string]any{
			"input_tokens": 0, "output_tokens": 0,
			"cache_creation_tokens": 0, "cache_read_tokens": 0,
			"cost": map[string]any{"total": 0.0},
		},
	}))

	c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1}
	runObj := testRun(t, defaultProfile("pi"), c, statsPath)
	var res struct {
		Verdict string
		Reasons []string
	}
	if got := agent(runObj, Review, "review", &res); got != Ok {
		t.Fatalf("agent = %v", got)
	}
	st := readLastStats(t, statsPath)
	if st.UsageUnknown || st.Turns != 1 {
		t.Fatalf("expected UsageUnknown=false and Turns=1, got %+v", st)
	}
}

func TestPiNoAssistantTurnsUnknownAndMalformedLinesSkipped(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	statsPath := filepath.Join(dir, "stats.jsonl")

	t.Setenv("SM_TEST_STDOUT", "not-json\n{\"type\":\"session\",\"id\":\"s1\"}\n{bad-json\n")
	c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1}
	runObj := testRun(t, defaultProfile("pi"), c, statsPath)
	if got := agent(runObj, Review, "review", new(any)); got != Invalid {
		t.Fatalf("agent = %v, want Invalid", got)
	}
	st := readLastStats(t, statsPath)
	if !st.UsageUnknown || st.Turns != 0 {
		t.Fatalf("expected UsageUnknown=true and Turns=0, got %+v", st)
	}
}

func TestSpanEventsHaveRequiredMetadataAndRFC3339Nano(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_WORKER", "test-worker-1")
	cost := 0.1
	t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"verdict":"PASS","reasons":[]}`, &cost))

	evPath := filepath.Join(scratch, "events.jsonl")
	id := RunID{Repo: dir, Issue: 42, Attempt: 2}
	ew, err := NewEventWriter(evPath, id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ew.Close()
	sw := NewStatsWriter(filepath.Join(dir, "stats.jsonl"), id)
	runObj, err := NewRun(id, defaultProfile("pi"), context.Background(), RunOptions{
		Ctx:        &Ctx{Repo: dir, Scratch: scratch, Issue: 42},
		Events:     ew,
		Stats:      sw,
		Sandbox:    SandboxConfig{Off: true},
		ScratchDir: scratch,
	})
	if err != nil {
		t.Fatal(err)
	}

	var res struct {
		Verdict string
		Reasons []string
	}
	if got := agent(runObj, Review, "review", &res); got != Ok {
		t.Fatalf("agent = %v", got)
	}
	ew.Close()

	b, err := os.ReadFile(evPath)
	if err != nil {
		t.Fatal(err)
	}
	var starts, ends int
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid json line %q: %v", line, err)
		}
		if ts, _ := m["t"].(string); ts != "" {
			if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
				t.Fatalf("timestamp %q not RFC3339Nano: %v", ts, err)
			}
		}
		ev, _ := m["event"].(string)
		if ev != "span_start" && ev != "span_end" {
			continue
		}
		for _, forbidden := range []string{"state", "out", "exit", "url"} {
			if _, found := m[forbidden]; found {
				t.Fatalf("span event %s contains forbidden key %q: %s", ev, forbidden, line)
			}
		}
		for _, req := range []string{"run_id", "attempt", "worker", "model", "prompt_hash", "start", "span_id", "phase", "kind"} {
			if _, found := m[req]; !found {
				t.Fatalf("span event %s missing %q: %s", ev, req, line)
			}
		}
		if m["worker"] != "test-worker-1" {
			t.Fatalf("worker = %v, want test-worker-1", m["worker"])
		}
		if ev == "span_start" {
			starts++
		} else {
			ends++
			if _, ok := m["end"]; !ok {
				t.Fatalf("span_end missing end: %s", line)
			}
			if dur, ok := m["duration_ms"].(float64); !ok || dur < 0 {
				t.Fatalf("span_end invalid duration_ms: %s", line)
			}
		}
	}
	if starts == 0 || starts != ends {
		t.Fatalf("mismatched spans: starts=%d ends=%d", starts, ends)
	}
}

func TestMonotonicDurationIgnoresWallClockJump(t *testing.T) {
	var emitted []map[string]any
	tr := &tracer{
		runID:   "run-mono",
		attempt: 1,
		worker:  "w1",
		elapsed: func(time.Time) time.Duration { return 1234 * time.Millisecond },
		emit:    func(kv map[string]any) { emitted = append(emitted, kv) },
	}
	sp := tr.begin(nil, "prepare", "state", spanMeta{})
	sp.end(map[string]any{"result": "ok", "ok": true})
	if len(emitted) != 2 || emitted[1]["duration_ms"] != 1234 {
		t.Fatalf("emitted = %+v, want duration_ms=1234", emitted)
	}
}

func TestStateSpansCoverDeterministicAndAgentStates(t *testing.T) {
	scratch := t.TempDir()
	evPath := filepath.Join(scratch, "events.jsonl")
	id := RunID{Repo: t.TempDir(), Issue: 7, Attempt: 1}
	ew, err := NewEventWriter(evPath, id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var st StepTable = *defaultSteps()
	st[Prepare].Run = func(r *Run) Out { return Ok }
	st[Plan].Run = func(r *Run) Out { return Direct }
	st[Execute].Run = func(r *Run) Out { return Ok }
	st[Check].Run = func(r *Run) Out { return Pass }
	st[Review].Run = func(r *Run) Out { return Pass }
	st[Publish].Run = func(r *Run) Out { return Ok }

	runObj, err := NewRun(id, defaultProfile("pi"), context.Background(), RunOptions{
		Ctx:        &Ctx{Repo: id.Repo, Scratch: scratch, Issue: 7},
		Events:     ew,
		Steps:      &st,
		ScratchDir: scratch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if exit := run(runObj, Prepare); exit != Ready {
		t.Fatalf("exit = %v, want Ready", exit)
	}
	ew.Close()

	b, _ := os.ReadFile(evPath)
	seen := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(line), &m)
		if m["event"] == "span_end" && m["kind"] == "state" {
			ph, _ := m["phase"].(string)
			mod, _ := m["model"].(string)
			seen[ph] = mod
		}
	}
	for _, det := range []string{"prepare", "check", "publish"} {
		mod, ok := seen[det]
		if !ok || mod != "" {
			t.Fatalf("deterministic state %s: ok=%v model=%q", det, ok, mod)
		}
	}
	for _, ag := range []string{"plan", "execute", "review"} {
		mod, ok := seen[ag]
		if !ok || mod == "" {
			t.Fatalf("agent state %s: ok=%v model=%q", ag, ok, mod)
		}
	}
}

func TestSubphaseSpansNestUnderState(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
if [ "$1" = "auth" ]; then
  if [ "$2" = "check" ]; then echo '{"status":"ready","provider":"p","authType":"api"}'; fi
  exit 0
fi
printf '%s' "$SM_TEST_STDOUT"
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cost := 0.05
	t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"verdict":"PASS","reasons":[]}`, &cost))

	evPath := filepath.Join(scratch, "events.jsonl")
	id := RunID{Repo: dir, Issue: 9, Attempt: 1}
	ew, err := NewEventWriter(evPath, id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	runObj, err := NewRun(id, defaultProfile("pi"), context.Background(), RunOptions{
		Ctx:        &Ctx{Repo: dir, Scratch: scratch, Issue: 9},
		Events:     ew,
		Stats:      NewStatsWriter(filepath.Join(dir, "stats.jsonl"), id),
		Sandbox:    SandboxConfig{Off: true},
		ScratchDir: scratch,
	})
	if err != nil {
		t.Fatal(err)
	}
	stateSpan := runObj.startStateSpan("check", spanMeta{})
	if _, err := checkCommand(runObj, dir, "echo hi"); err != nil {
		t.Fatal(err)
	}
	stateSpan.end(map[string]any{"result": "pass", "ok": true})

	revSpan := runObj.startStateSpan("review", spanMeta{Model: piDecisionModel})
	if err := runPiAuth(runObj, context.Background(), piDecisionModel, 5, "hash1"); err != nil {
		t.Fatal(err)
	}
	var res struct {
		Verdict string
		Reasons []string
	}
	if got := agent(runObj, Review, "review", &res); got != Ok {
		t.Fatalf("agent = %v", got)
	}
	revSpan.end(map[string]any{"result": "pass", "ok": true})
	ew.Close()

	b, _ := os.ReadFile(evPath)
	parents := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(line), &m)
		if m["event"] == "span_end" && m["kind"] == "subphase" {
			ph, _ := m["phase"].(string)
			pp, _ := m["parent_phase"].(string)
			pid, _ := m["parent_id"].(string)
			if pid != "" {
				parents[ph] = pp
			}
		}
	}
	for _, want := range []struct{ sub, parent string }{
		{"checkCommand", "check"},
		{"piAuth", "review"},
		{"sandbox", "review"},
		{"pi", "review"},
	} {
		if parents[want.sub] != want.parent {
			t.Fatalf("subphase %s parent_phase = %q, want %q (all=%+v)", want.sub, parents[want.sub], want.parent, parents)
		}
	}
}

func TestSpanConcurrencySafe(t *testing.T) {
	scratch := t.TempDir()
	evPath := filepath.Join(scratch, "events.jsonl")
	id := RunID{Repo: t.TempDir(), Issue: 11, Attempt: 1}
	ew, err := NewEventWriter(evPath, id, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	runObj, err := NewRun(id, defaultProfile("pi"), context.Background(), RunOptions{
		Events:     ew,
		ScratchDir: scratch,
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sp := runObj.startSubphase("pi", spanMeta{})
			sp.end(map[string]any{"ok": true})
		}()
	}
	wg.Wait()
	ew.Close()

	b, _ := os.ReadFile(evPath)
	ids := map[string]bool{}
	ends := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if m["event"] == "span_end" {
			ends++
			sid, _ := m["span_id"].(string)
			if ids[sid] {
				t.Fatalf("duplicate span_id %s", sid)
			}
			ids[sid] = true
		}
	}
	if ends != 12 {
		t.Fatalf("ends = %d, want 12", ends)
	}
}

func TestReadRunIgnoresSpanEvents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "412")
	os.MkdirAll(dir, 0o755)
	ev := `{"event":"span_start","span_id":"s1","phase":"prepare","kind":"state","t":"2026-11-20T10:00:00.000000001Z"}
{"event":"span_end","span_id":"s1","phase":"prepare","kind":"state","duration_ms":50,"result":"ok","t":"2026-11-20T10:00:00.050000000Z"}
{"state":"prepare","out":"ok","cost_usd":0,"t":"2026-11-20T10:00:00Z"}
{"state":"plan","out":"direct","cost_usd":0.1}
`
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(ev), 0o644)
	rs, ok := readRun(dir, time.Now())
	if !ok || len(rs.Steps) != 2 || rs.Live != "execute" || rs.Cost != 0.1 {
		t.Fatalf("readRun = %+v, ok=%v", rs, ok)
	}
}

func TestReportLatencyPercentilesCacheAndThroughput(t *testing.T) {
	stats := strings.Join([]string{
		`{"state":"execute","provider":"pi","model":"m1","duration_ms":100,"input_tokens":100,"cache_read_tokens":200,"cache_creation_tokens":100,"output_tokens":50,"cost_usd":0.1}`,
		`{"state":"execute","provider":"pi","model":"m1","duration_ms":200,"input_tokens":100,"cache_read_tokens":200,"cache_creation_tokens":100,"output_tokens":100,"cost_usd":0.2}`,
		`{"state":"execute","provider":"pi","model":"m1","duration_ms":300,"input_tokens":100,"cache_read_tokens":200,"cache_creation_tokens":100,"output_tokens":150,"cost_usd":0.3}`,
		`{"state":"execute","provider":"pi","model":"m1","duration_ms":400,"input_tokens":100,"cache_read_tokens":200,"cache_creation_tokens":100,"output_tokens":200,"cost_usd":0.4}`,
	}, "\n")
	got := report([]byte(stats))
	for _, want := range []string{
		"model=m1 p50=200ms p90=400ms total=1000ms (n=4)",
		"cache hit: 50.0% (cache_read=800 input=400 cache_create=400)",
		"output: 500.0 tok/s (tokens=500 duration_ms=1000)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestReportBouncesFromEventFixture(t *testing.T) {
	stats := `{"state":"execute","provider":"pi","model":"m1","duration_ms":1000,"input_tokens":50,"cache_read_tokens":50,"cache_creation_tokens":0,"output_tokens":100,"cost_usd":0.1}`
	// Run 1: first-pass pass; Run 2: bounces across check->execute, review->execute, execute->plan, invalid retry, timeout, over-budget.
	ev := strings.Join([]string{
		`{"event":"span_end","kind":"state","phase":"prepare","model":"","duration_ms":42}`,
		`{"state":"prepare","out":"ok","run_id":"r1"}`,
		`{"state":"plan","out":"direct","run_id":"r1"}`,
		`{"state":"execute","out":"ok","run_id":"r1"}`,
		`{"state":"check","out":"pass","run_id":"r1"}`,
		`{"state":"review","out":"pass","run_id":"r1"}`,
		`{"exit":"ready","run_id":"r1"}`,
		`{"state":"execute","out":"invalid","run_id":"r2"}`,
		`{"state":"execute","out":"ok","run_id":"r2"}`,
		`{"state":"check","out":"fail","run_id":"r2"}`,
		`{"state":"execute","out":"ok","run_id":"r2"}`,
		`{"state":"review","out":"fail","run_id":"r2"}`,
		`{"state":"execute","out":"blocked","run_id":"r2"}`,
		`{"state":"plan","out":"over-budget","run_id":"r2"}`,
		`{"state":"review","out":"timeout","run_id":"r2"}`,
		`{"exit":"gave-up","run_id":"r2"}`,
	}, "\n")
	got := report([]byte(stats), []byte(ev))
	for _, want := range []string{
		"latency prepare (-): p50=42ms p90=42ms total=42ms (n=1)",
		"first-pass pass rate: 1/2 (50.0%)",
		"bounces: check->execute=1 review->execute=1 re-plans=1 invalid-retries=1 timeouts=1 over-budget=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestAllowJSONLegacyCompatible(t *testing.T) {
	in := "\nnot-json\n" +
		`{"state":"review","run_id":"r1","worker":"w1","tool_calls":{"Read":3,"StructuredOutput":1},"bash_commands":{"git status":1}}` + "\n"
	got := allowJSON([]byte(in))
	var parsed map[string]string
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("allowJSON invalid json: %v\n%s", err, got)
	}
	if _, ok := parsed["review"]; !ok || len(parsed) != 1 {
		t.Fatalf("unexpected allowJSON map: %+v", parsed)
	}
}

func TestPercentileEdgeCases(t *testing.T) {
	if got := percentile(nil, 0.5); got != 0 {
		t.Fatalf("empty percentile = %d", got)
	}
	if got := percentile([]int{42}, 0.9); got != 42 {
		t.Fatalf("single percentile = %d", got)
	}
	if agg := computeLatencyAgg([]int{0, -5, 0}); agg.N != 0 || agg.TotalMs != 0 {
		t.Fatalf("non-positive durations should be excluded: %+v", agg)
	}
	if !slices.Equal([]int{percentile([]int{10, 20, 30, 40}, 0.5), percentile([]int{10, 20, 30, 40}, 0.9)}, []int{20, 40}) {
		t.Fatal("unexpected p50/p90 for 4 elements")
	}
}

func TestRunTelemetrySummaryAndAPIState(t *testing.T) {
	root := t.TempDir()
	id := RunID{Repo: t.TempDir(), Issue: 55, Attempt: 1}
	runDir := runScratchUnder(root, id)
	os.MkdirAll(runDir, 0o755)
	ev := strings.Join([]string{
		`{"event":"span_end","kind":"state","phase":"prepare","model":"","duration_ms":25,"result":"ok","ok":true}`,
		`{"event":"span_end","kind":"subphase","parent_phase":"check","phase":"checkCommand","model":"","duration_ms":15,"result":"ok","ok":true}`,
		`{"state":"prepare","out":"ok","run_id":"r1"}`,
		`{"state":"execute","out":"ok","run_id":"r1"}`,
		`{"state":"check","out":"pass","run_id":"r1"}`,
		`{"state":"review","out":"pass","run_id":"r1"}`,
	}, "\n")
	os.WriteFile(filepath.Join(runDir, "events.jsonl"), []byte(ev), 0o644)

	tel := runTelemetry(filepath.Join(runDir, "events.jsonl"))
	if len(tel.Phases) != 2 || tel.FirstPassOK != 1 || tel.FirstPassRuns != 1 {
		t.Fatalf("runTelemetry = %+v", tel)
	}

	payload := statePayload("55", runDir, filepath.Join(runDir, "events.jsonl"), id.String())
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Phases        []phaseMetric `json:"phases"`
		FirstPassOK   int           `json:"first_pass_ok"`
		FirstPassRuns int           `json:"first_pass_runs"`
		Bounces       bounceCounts  `json:"bounces"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Phases) != 2 || resp.FirstPassOK != 1 || resp.FirstPassRuns != 1 {
		t.Fatalf("/api/state telemetry = %+v", resp)
	}
}
