package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUnitWaves(t *testing.T) {
	// Independent units share wave 0.
	indep := []Unit{
		{ID: "a", Title: "A", Points: []string{"p1"}},
		{ID: "b", Title: "B", Points: []string{"p2"}},
		{ID: "c", Title: "C", Points: []string{"p3"}},
	}
	if got := unitWaves(indep); !reflect.DeepEqual(got, [][]int{{0, 1, 2}}) {
		t.Fatalf("independent waves = %v, want [[0 1 2]]", got)
	}

	// Chain a <- b <- c.
	chain := []Unit{
		{ID: "a", Title: "A", Points: []string{"p1"}},
		{ID: "b", Title: "B", Points: []string{"p2"}, DependsOn: []string{"a"}},
		{ID: "c", Title: "C", Points: []string{"p3"}, DependsOn: []string{"b"}},
	}
	if got := unitWaves(chain); !reflect.DeepEqual(got, [][]int{{0}, {1}, {2}}) {
		t.Fatalf("chain waves = %v, want [[0] [1] [2]]", got)
	}

	// Diamond: a -> {b, c} -> d.
	diamond := []Unit{
		{ID: "a", Title: "A", Points: []string{"p1"}},
		{ID: "b", Title: "B", Points: []string{"p2"}, DependsOn: []string{"a"}},
		{ID: "c", Title: "C", Points: []string{"p3"}, DependsOn: []string{"a"}},
		{ID: "d", Title: "D", Points: []string{"p4"}, DependsOn: []string{"b", "c"}},
	}
	if got := unitWaves(diamond); !reflect.DeepEqual(got, [][]int{{0}, {1, 2}, {3}}) {
		t.Fatalf("diamond waves = %v, want [[0] [1 2] [3]]", got)
	}

	// Mixed explicit Parallel opt-in keeps non-parallel units in singleton waves.
	mixed := []Unit{
		{ID: "a", Title: "A", Points: []string{"p1"}, Parallel: true},
		{ID: "b", Title: "B", Points: []string{"p2"}, Parallel: false},
		{ID: "c", Title: "C", Points: []string{"p3"}, Parallel: true},
	}
	if got := unitWaves(mixed); !reflect.DeepEqual(got, [][]int{{0, 2}, {1}}) {
		t.Fatalf("mixed parallel waves = %v, want [[0 2] [1]]", got)
	}
}

func TestValidateUnitGraph(t *testing.T) {
	for _, tc := range []struct {
		name  string
		units []Unit
	}{
		{
			name: "unknown dependency",
			units: []Unit{
				{ID: "a", Title: "A", Points: []string{"p1"}, DependsOn: []string{"missing"}},
			},
		},
		{
			name: "self dependency",
			units: []Unit{
				{ID: "a", Title: "A", Points: []string{"p1"}, DependsOn: []string{"a"}},
			},
		},
		{
			name: "duplicate dependency",
			units: []Unit{
				{ID: "a", Title: "A", Points: []string{"p1"}},
				{ID: "b", Title: "B", Points: []string{"p2"}, DependsOn: []string{"a", "a"}},
			},
		},
		{
			name: "cycle",
			units: []Unit{
				{ID: "a", Title: "A", Points: []string{"p1"}, DependsOn: []string{"b"}},
				{ID: "b", Title: "B", Points: []string{"p2"}, DependsOn: []string{"a"}},
			},
		},
	} {
		if err := validateUnitGraph(tc.units); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestPlanSchemaUnitDependencies(t *testing.T) {
	raw := `{"status":"plan","objective":"obj","points":["p1"],"points_derived":false,"files":["a.go"],"verification":"default","needs_investigation":true,"fits_one_pr":true,"units":[{"id":"u1","title":"first","points":["p1"],"parallel":true},{"id":"u2","title":"second","points":["p2"],"depends_on":["u1"]}]}`
	var res planResult
	if err := validateResult([]byte(raw), steps[Plan].Schema, &res); err != nil {
		t.Fatalf("valid plan with depends_on/parallel rejected: %v", err)
	}
	if len(res.Units) != 2 || !res.Units[0].Parallel || !reflect.DeepEqual(res.Units[1].DependsOn, []string{"u1"}) {
		t.Fatalf("decoded units = %+v", res.Units)
	}

	unknownField := `{"status":"plan","objective":"obj","points":["p1"],"points_derived":false,"files":["a.go"],"verification":"default","needs_investigation":true,"fits_one_pr":true,"units":[{"id":"u1","title":"first","points":["p1"],"extra":1}]}`
	if err := decodeStrict([]byte(unknownField), &res); err == nil {
		t.Fatalf("expected unknown unit field to be rejected by decodeStrict")
	}

	missingRequired := `{"status":"plan","objective":"obj","points":["p1"],"points_derived":false,"files":["a.go"],"verification":"default","needs_investigation":true,"fits_one_pr":true,"units":[{"id":"u1","title":"first"}]}`
	if err := validateResult([]byte(missingRequired), steps[Plan].Schema, &res); err == nil {
		t.Fatalf("expected missing required unit field to be rejected")
	}
}

func TestRunParallelMergesEvidenceInPlanOrder(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	out1 := piOutput(t, `{"status":"evidence","evidence":"ev-one","handoff":"h1"}`, &cost)
	out2 := piOutput(t, `{"status":"evidence","evidence":"ev-two","handoff":"h2"}`, &cost)
	t.Setenv("SM_OUT_1", out1)
	t.Setenv("SM_OUT_2", out2)

	// Unit 1 waits for unit 2's done marker so unit 2 always finishes first.
	marker := filepath.Join(dir, "u2.done")
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
prompt=""
for a in "$@"; do
  case "$a" in @*) prompt="${a#@}";; esac
done
if grep -q "Unit 1 of 2" "$prompt"; then
  i=0
  while [ ! -f "`+marker+`" ] && [ $i -lt 200 ]; do
    sleep 0.01
    i=$((i+1))
  done
  printf '%s' "$SM_OUT_1"
else
  printf 'done' > "`+marker+`"
  printf '%s' "$SM_OUT_2"
fi
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 2
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "u1", Title: "First", Points: []string{"p1"}, Parallel: true},
			{ID: "u2", Title: "Second", Points: []string{"p2"}, Parallel: true},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != Ok {
		t.Fatalf("investigate = %v, want Ok", got)
	}
	idx1 := strings.Index(c.Evidence, "## Unit u1\nev-one")
	idx2 := strings.Index(c.Evidence, "## Unit u2\nev-two")
	if idx1 < 0 || idx2 < 0 || idx1 > idx2 {
		t.Fatalf("evidence not merged in plan order:\n%s", c.Evidence)
	}
	if !strings.Contains(c.Handoff, "- u1: h1\n- u2: h2") {
		t.Fatalf("handoff not merged in plan order: %q", c.Handoff)
	}
}

func TestRunParallelWaveHandoff(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	t.Setenv("SM_OUT_1", piOutput(t, `{"status":"evidence","evidence":"ev1","handoff":"from-u1"}`, &cost))
	t.Setenv("SM_OUT_2", piOutput(t, `{"status":"evidence","evidence":"ev2","handoff":"from-u2"}`, &cost))
	t.Setenv("SM_OUT_3", piOutput(t, `{"status":"evidence","evidence":"ev3","handoff":""}`, &cost))

	promptLog := filepath.Join(dir, "prompts.log")
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
prompt=""
for a in "$@"; do
  case "$a" in @*) prompt="${a#@}";; esac
done
if grep -q "Unit 1 of 3" "$prompt"; then
  printf 'U1:%s\n' "$(grep -c 'from-u2' "$prompt")" >> "`+promptLog+`"
  printf '%s' "$SM_OUT_1"
elif grep -q "Unit 2 of 3" "$prompt"; then
  printf 'U2:%s\n' "$(grep -c 'from-u1' "$prompt")" >> "`+promptLog+`"
  printf '%s' "$SM_OUT_2"
else
  printf 'U3:%s,%s\n' "$(grep -c 'from-u1' "$prompt")" "$(grep -c 'from-u2' "$prompt")" >> "`+promptLog+`"
  printf '%s' "$SM_OUT_3"
fi
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 2
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "u1", Title: "Wave0-A", Points: []string{"p1"}},
			{ID: "u2", Title: "Wave0-B", Points: []string{"p2"}},
			{ID: "u3", Title: "Wave1", Points: []string{"p3"}, DependsOn: []string{"u1", "u2"}},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != More {
		t.Fatalf("wave 0 investigate = %v, want More", got)
	}
	if got := investigate(r); got != Ok {
		t.Fatalf("wave 1 investigate = %v, want Ok", got)
	}
	b, _ := os.ReadFile(promptLog)
	got := string(b)
	if !strings.Contains(got, "U1:0") || !strings.Contains(got, "U2:0") {
		t.Fatalf("same-wave units saw sibling handoff:\n%s", got)
	}
	if !strings.Contains(got, "U3:1,1") {
		t.Fatalf("wave 1 unit did not see wave 0 handoffs:\n%s", got)
	}
}

func TestRunParallelSlotsCap(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	t.Setenv("SM_OUT", piOutput(t, `{"status":"evidence","evidence":"ok","handoff":""}`, &cost))

	seqLog := filepath.Join(dir, "seq.log")
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
echo "start" >> "`+seqLog+`"
echo "end" >> "`+seqLog+`"
printf '%s' "$SM_OUT"
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 1
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "u1", Title: "A", Points: []string{"p1"}},
			{ID: "u2", Title: "B", Points: []string{"p2"}},
			{ID: "u3", Title: "C", Points: []string{"p3"}},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != Ok {
		t.Fatalf("investigate = %v, want Ok", got)
	}
	b, _ := os.ReadFile(seqLog)
	lines := strings.Fields(string(b))
	if len(lines) != 6 {
		t.Fatalf("expected 6 start/end lines, got %v", lines)
	}
	for i := 0; i < len(lines); i += 2 {
		if lines[i] != "start" || lines[i+1] != "end" {
			t.Fatalf("Concurrency=1 did not serialize units: %v", lines)
		}
	}

	// Also verify slots semaphore directly caps concurrent holders at 2 across 5 workers.
	s := newSlots(2)
	var active, maxSeen atomic.Int32
	entered := make(chan struct{}, 5)
	release := make(chan struct{})
	done := make(chan struct{}, 5)
	for i := 0; i < 5; i++ {
		go func() {
			s.acquire()
			cur := active.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			active.Add(-1)
			s.release()
			done <- struct{}{}
		}()
	}
	<-entered
	<-entered
	close(release)
	for i := 0; i < 5; i++ {
		<-done
	}
	if maxSeen.Load() > 2 {
		t.Fatalf("max concurrent slots = %d, want <= 2", maxSeen.Load())
	}
}

func TestRunParallelPerUnitScratch(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	t.Setenv("SM_OUT", piOutput(t, `{"status":"evidence","evidence":"ok","handoff":""}`, &cost))

	scratchLog := filepath.Join(dir, "scratch.log")
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
prompt=""
for a in "$@"; do
  case "$a" in @*) prompt="${a#@}";; esac
done
grep "Scratch directory:" "$prompt" >> "`+scratchLog+`"
printf '%s' "$SM_OUT"
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 2
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "alpha", Title: "Alpha", Points: []string{"p1"}},
			{ID: "beta", Title: "Beta", Points: []string{"p2"}},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != Ok {
		t.Fatalf("investigate = %v, want Ok", got)
	}
	b, _ := os.ReadFile(scratchLog)
	got := string(b)
	if !strings.Contains(got, "unit-alpha") || !strings.Contains(got, "unit-beta") {
		t.Fatalf("dispatch prompts missing per-unit scratch subdirectories:\n%s", got)
	}
}

func TestRunParallelWaveFailureAtomicity(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	t.Setenv("SM_OUT_OK", piOutput(t, `{"status":"evidence","evidence":"ev1","handoff":"h1"}`, &cost))
	t.Setenv("SM_OUT_BAD", piOutput(t, `not-json`, &cost))

	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
prompt=""
for a in "$@"; do
  case "$a" in @*) prompt="${a#@}";; esac
done
if grep -q "Unit 1 of 2" "$prompt"; then
  printf '%s' "$SM_OUT_OK"
else
  printf '%s' "$SM_OUT_BAD"
fi
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 2
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "u1", Title: "First", Points: []string{"p1"}},
			{ID: "u2", Title: "Second", Points: []string{"p2"}},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != Invalid {
		t.Fatalf("investigate = %v, want Invalid", got)
	}
	if c.Evidence != "" || c.Handoff != "" || c.UnitIdx != 0 || len(c.CompletedUnits) != 0 {
		t.Fatalf("failed wave mutated Ctx: %+v", c)
	}
}

func TestInvestigateProcessesWaves(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	cost := 0.1
	t.Setenv("SM_OUT", piOutput(t, `{"status":"evidence","evidence":"ok","handoff":"h"}`, &cost))

	orderLog := filepath.Join(dir, "order.log")
	writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
prompt=""
for a in "$@"; do
  case "$a" in @*) prompt="${a#@}";; esac
done
if grep -q "Unit 1 of 3" "$prompt"; then
  echo "u0" >> "`+orderLog+`"
elif grep -q "Unit 2 of 3" "$prompt"; then
  echo "u1" >> "`+orderLog+`"
else
  echo "u2" >> "`+orderLog+`"
fi
printf '%s' "$SM_OUT"
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Unit 0 depends on unit 2: wave 0 is [1, 2], wave 1 is [0].
	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit, p.Concurrency = 1, 5, 2
	c := &Ctx{
		Repo: dir, Scratch: scratch, Issue: 1, Objective: "obj", RunBudget: 5,
		Units: []Unit{
			{ID: "u0", Title: "Dependent", Points: []string{"p0"}, DependsOn: []string{"u2"}},
			{ID: "u1", Title: "Indep1", Points: []string{"p1"}},
			{ID: "u2", Title: "Indep2", Points: []string{"p2"}},
		},
	}
	r := testRun(t, p, c, "")
	if got := investigate(r); got != More {
		t.Fatalf("first wave = %v, want More", got)
	}
	if c.UnitIdx != 0 {
		t.Fatalf("after wave 0, UnitIdx = %d, want 0 (first incomplete unit)", c.UnitIdx)
	}
	if !c.CompletedUnits["u1"] || !c.CompletedUnits["u2"] || c.CompletedUnits["u0"] {
		t.Fatalf("unexpected CompletedUnits after wave 0: %+v", c.CompletedUnits)
	}

	// Save and reload Ctx to verify wave state round-trips through ctx.json.
	saveCtx(r)
	raw, err := os.ReadFile(filepath.Join(scratch, "ctx.json"))
	if err != nil {
		t.Fatal(err)
	}
	var reloaded Ctx
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatal(err)
	}
	r.Ctx = &reloaded

	if got := investigate(r); got != Ok {
		t.Fatalf("second wave = %v, want Ok", got)
	}
	if r.Ctx.UnitIdx != 3 {
		t.Fatalf("after wave 1, UnitIdx = %d, want 3", r.Ctx.UnitIdx)
	}
	b, _ := os.ReadFile(orderLog)
	lines := strings.Fields(string(b))
	if len(lines) != 3 || lines[2] != "u0" {
		t.Fatalf("dependent unit u0 did not run in wave 1 after u2: %v", lines)
	}
}
