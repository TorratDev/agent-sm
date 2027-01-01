package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every (state, out) a step may return must have a rule: next() must not panic.
func TestTableHasNoHoles(t *testing.T) {
	for i, st := range steps[:numStates] { // Summarize sits outside the graph
		s := State(i)
		if st.Name == "" || st.Run == nil || len(st.Outs) == 0 {
			t.Errorf("state %d is not fully declared: %+v", i, st)
		}
		if agentStep := st.Role != ""; agentStep != (st.Schema != "") {
			t.Errorf("%v: an agent step needs Role and Schema together", s)
		}
		for _, o := range st.Outs {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("hole: state=%v out=%v: %v", s, o, r)
					}
				}()
				next(s, o, [numStates]int{})
			}()
		}
	}
}

func TestLimits(t *testing.T) {
	var v [numStates]int
	v[Execute] = maxExecute
	if n := next(Check, Fail, v); n.Exit != GaveUp {
		t.Errorf("check fail at limit = %+v, want gave-up", n)
	}
	v[Execute] = 1
	if n := next(Review, Fail, v); n.State != Execute {
		t.Errorf("review fail = %+v, want execute", n)
	}
	v[Review] = maxInvalid
	if n := next(Review, Invalid, v); n.Exit != Errored {
		t.Errorf("repeated invalid = %+v, want errored", n)
	}
	v[Review] = 1
	if n := next(Review, Invalid, v); n.State != Review {
		t.Errorf("first invalid = %+v, want retry", n)
	}
	v[Plan] = 1
	if n := next(Execute, Blocked, v); n.State != Plan {
		t.Errorf("first blocked execute = %+v, want re-plan", n)
	}
	v[Plan] = maxPlan
	if n := next(Execute, Blocked, v); n.Exit != GaveUp {
		t.Errorf("blocked execute after re-plan = %+v, want gave-up", n)
	}
	if n := next(Execute, Fail, v); n.Exit != Errored {
		t.Errorf("execute management failure = %+v, want errored", n)
	}
}

func TestReportFindsUnused(t *testing.T) {
	in := `{"state":"review","tools_listed":["Read","Bash","Edit","StructuredOutput"],"mcp_servers":["claude.ai Notion","claude.ai Canva"],"tool_calls":{"Read":3,"mcp__claude_ai_Notion__notion-search":1,"StructuredOutput":1},"denied_tools":{"Bash":2},"denied_sample":["Bash {\"command\":\"ls\"}"],"cost_usd":0.1,"turns":2}`
	got := report([]byte(in))
	for _, want := range []string{"TRIM tools (listed, never called) 2: Bash, Edit", "TRIM (no calls): claude.ai Canva", "Read x3", "DENIED (wanted, not allowed; add to allow list or fix the prompt): Bash x2", "e.g. Bash"} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q in:\n%s", want, got)
		}
	}
}

func TestCmdWords(t *testing.T) {
	got := strings.Join(cmdWords("cd /x; rtk grep -rn foo . | head -3 && git log --oneline; for a in 1; do ls $a; done"), ",")
	if want := "cd,rtk grep,head,git log,ls"; got != want {
		t.Errorf("cmdWords = %q, want %q", got, want)
	}
}

func TestDependencies(t *testing.T) {
	if d := dependencies("## Depends on / Related\n- **Parent:** #73\n- Related: #9\n"); len(d) != 0 {
		t.Errorf("parent/related are not dependencies: %v", d)
	}
	d := dependencies("## Dependencies\n- #5\n- Parent: #7\n- #8 first\n\n## Rules\n#99")
	if len(d) != 2 || d[0] != 5 || d[1] != 8 {
		t.Errorf("dependencies = %v, want [5 8]", d)
	}
	if d := dependencies("## Depends on\n- **Depends on:** #12\n- note #3"); len(d) != 1 || d[0] != 12 {
		t.Errorf("depends-on line = %v, want [12]", d)
	}
	body := "## Dependencies\nSibling `depends_on`: `[]`.\n\n" +
		"Story gates remain #54 -> #21/#22 -> #23 -> #24.\n" +
		"See #20's checkpoint; this does not depend on #99.\n\n" +
		"## Branching\n- Base branch: `feature` (parent Story #21)."
	if d := dependencies(body); len(d) != 0 {
		t.Errorf("contextual references became blockers: %v", d)
	}
	if d := dependencies("## Dependencies\n**Depends on:** #12\nBlocked by #13\n1. #14\n+ #15"); !slices.Equal(d, []int{12, 13, 14, 15}) {
		t.Errorf("explicit entries = %v, want [12 13 14 15]", d)
	}
}

func TestCmdWordsIgnoresHeredocAndQuotes(t *testing.T) {
	cmd := "python3 - <<'EOF'\nimport re\nassert x; the = 1\nEOF\ngrep -n \"a; b | c\" f && 021408f8 Bite"
	if got, want := strings.Join(cmdWords(cmd), ","), "python3,grep"; got != want {
		t.Errorf("cmdWords = %q, want %q", got, want)
	}
}

func TestUnitLoop(t *testing.T) {
	var v [numStates]int
	if n := next(Investigate, More, v); n.State != Investigate {
		t.Errorf("more units = %+v, want investigate again", n)
	}
	v[Investigate] = maxInvalid
	if n := next(Investigate, Invalid, v); n.Exit != Errored {
		t.Errorf("repeated invalid in one unit = %+v, want errored", n)
	}
	if n := next(Plan, Direct, v); n.State != Execute {
		t.Errorf("direct = %+v, want execute", n)
	}
}

func TestResume(t *testing.T) {
	table := defaultSteps()
	table[Review].Run = func(r *Run) Out { r.Ctx.Verdict = "fine"; return Pass }
	table[Publish].Run = func(*Run) Out { return Ok }
	dir := t.TempDir()
	id := RunID{Repo: canonicalMainRepo(dir), Issue: 7, Attempt: 0}
	if id.Repo == "" {
		id.Repo = "old"
	}
	saveCtx(&Run{scratchDir: dir, Ctx: &Ctx{Issue: 7, Scratch: dir, Repo: id.Repo, Evidence: "kept"}})

	r := testRun(t, defaultProfile("pi"), &Ctx{Issue: 7, Scratch: dir, Repo: id.Repo}, "")
	r.ID = id
	r.Steps = table
	r.Record.RunID = id.String()
	r.Record.Repo = id.Repo
	s, err := resume(r, "review")
	if err != nil || s != Review || r.Ctx.Repo != id.Repo || r.Ctx.Evidence != "kept" {
		t.Fatalf("resume = %v, %v, ctx %+v", s, err, r.Ctx)
	}
	if e := run(r, s); e != Ready {
		t.Errorf("resumed run = %v, want ready", e)
	}
	again := testRun(t, defaultProfile("pi"), &Ctx{Issue: 7, Scratch: dir, Repo: id.Repo}, "")
	again.ID = id
	again.Record.RunID = id.String()
	again.Record.Repo = id.Repo
	if _, err := resume(again, "publish"); err != nil || again.Ctx.Verdict != "fine" {
		t.Errorf("run did not save its steps: %v, %+v", err, again.Ctx)
	}
	if _, err := resume(again, "prepare"); err == nil {
		t.Error("--from prepare accepted")
	}
	wrong := testRun(t, defaultProfile("pi"), &Ctx{Issue: 8, Scratch: dir, Repo: id.Repo}, "")
	if _, err := resume(wrong, "review"); err == nil {
		t.Error("another issue's ctx.json accepted")
	}
}

func TestReadRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "412")
	os.MkdirAll(dir, 0o755)
	ev := `{"state":"prepare","out":"ok","cost_usd":0,"t":"2026-11-20T10:00:00Z"}
{"state":"plan","out":"direct","cost_usd":0.1}
{"state":"execute","out":"ok","cost_usd":0.4}
{"state":"check","out":"fail","cost_usd":0.4}
`
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(ev), 0o644)
	os.WriteFile(filepath.Join(dir, "ctx.json"), []byte(`{"Title":"Retry queue jobs","Feedback":"check failed: go vet\nlots of output","Verdict":"review (REVISE):\n- add a test\n- more"}`), 0o644)

	rs, ok := readRun(dir, time.Now())
	if !ok || rs.Live != "execute" || rs.Exit != "" || rs.Stalled || len(rs.Steps) != 4 || rs.Cost != 0.4 ||
		rs.Title != "Retry queue jobs" || rs.Feedback != "check failed: go vet" || rs.Verdict != "review (REVISE): add a test" || rs.Started != "2026-11-20T10:00:00Z" {
		t.Fatalf("running run = %+v", rs)
	}
	if rs, _ := readRun(dir, time.Now().Add(stallAfter+time.Minute)); !rs.Stalled {
		t.Error("a run silent for longer than stallAfter is not stalled")
	}
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(ev+`{"event":"pr-opened","url":"https://x/pull/9"}
{"exit":"ready","cost_usd":0.9,"t":"2026-11-20T10:20:00Z"}
`), 0o644)
	if rs, _ := readRun(dir, time.Now().Add(time.Hour)); rs.Exit != "ready" || rs.Live != "" || rs.Stalled || rs.PR == "" || rs.Cost != 0.9 {
		t.Errorf("finished run = %+v", rs)
	}
	if _, ok := readRun(t.TempDir(), time.Now()); ok {
		t.Error("a directory without events.jsonl is not a run")
	}
	if live := liveState([]runStep{{"plan", "ok"}, {"investigate", "more"}}); live != "investigate" {
		t.Errorf("liveState after more = %q", live)
	}
}

func TestRunDirsFindsPageRuns(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, age time.Duration) string {
		dir := filepath.Join(root, rel)
		os.MkdirAll(dir, 0o755)
		f := filepath.Join(dir, "events.jsonl")
		os.WriteFile(f, []byte("{}\n"), 0o644)
		at := time.Now().Add(-age)
		os.Chtimes(f, at, at)
		return dir
	}
	cli := write("424", 0)
	write("repos/abc/570", time.Hour)
	retry := write("repos/abc/570/attempt-2", 0)
	write("repos/abc/notanissue", 0)
	got := runDirs(root)
	idCLI := RunID{Repo: "legacy-cli", Issue: 424, Attempt: 0}
	idRetry := RunID{Repo: "legacy-repo-abc", Issue: 570, Attempt: 2}
	if len(got) != 3 || got[idCLI] != cli || got[idRetry] != retry {
		t.Fatalf("runDirs = %v", got)
	}
}

func TestDismissRunHidesEveryCopy(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"359", "repos/abc/359/attempt-2", "repos/abc/570"} {
		os.MkdirAll(filepath.Join(root, rel), 0o755)
		os.WriteFile(filepath.Join(root, rel, "events.jsonl"), []byte("{}\n"), 0o644)
	}
	idCLI := RunID{Repo: "legacy-cli", Issue: 359, Attempt: 0}
	idRetry := RunID{Repo: "legacy-repo-abc", Issue: 359, Attempt: 2}
	id570 := RunID{Repo: "legacy-repo-abc", Issue: 570, Attempt: 0}
	if err := dismissRun(root, idRetry); err != nil {
		t.Fatal(err)
	}
	if got := runDirs(root); len(got) != 2 || got[id570] == "" || got[idCLI] == "" {
		t.Fatalf("runDirs after dismiss = %v", got)
	}
	if moved, _ := filepath.Glob(filepath.Join(root, "archive", "*", "repos", "abc", "359", "attempt-2", "events.jsonl")); len(moved) != 1 {
		t.Fatal("dismissed run was not kept under archive/")
	}
	if dismissRun(root, idRetry) == nil {
		t.Fatal("dismissing a gone run should fail")
	}
}

func fake(t *testing.T, runs map[State]func(*Run) Out) *StepTable {
	t.Helper()
	table := defaultSteps()
	for i := range table {
		o := table[i].Outs[0] // Ok or Pass: the forward edge
		table[i].Run = func(*Run) Out { return o }
	}
	for s, f := range runs {
		table[s].Run = f
	}
	return table
}

func testGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := shWithProfile(Profile{}, context.Background(), repo, "git", args...)
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func retryRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	testGit(t, dir, "init", "-q", "-b", "main", repo)
	testGit(t, repo, "config", "user.name", "test")
	testGit(t, repo, "config", "user.email", "test@example.com")
	testGit(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	remote := filepath.Join(dir, "remote.git")
	testGit(t, dir, "init", "-q", "--bare", remote)
	testGit(t, repo, "remote", "add", "origin", remote)
	testGit(t, repo, "push", "-q", "origin", "main")
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
if [ -n "$SM_TEST_GH_ARGS" ]; then printf '%s\n' "$@" >> "$SM_TEST_GH_ARGS"; fi
case "$1 $2" in
  "pr list")
    if [ "$SM_TEST_PR_ERROR" = 1 ]; then echo 'PR lookup failed' >&2; exit 1; fi
    if [ -n "$SM_TEST_PR_RESPONSE" ]; then printf '%s\n' "$SM_TEST_PR_RESPONSE"; exit; fi
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "--head" ]; then shift; head="$1"; fi
      shift
    done
    if [ "$head" = "$SM_TEST_PR_BRANCH" ]; then echo '[{"number":42}]'; else echo '[]'; fi;;
  "pr create") echo 'https://github.com/example/repo/pull/42';;
  "pr comment") :;;
  *) exit 1;;
esac
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return repo
}

func TestWriteStatsRecordsTimeRepoAndSharedPath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "stats.jsonl")
	id := RunID{Repo: "/src/app", Issue: 7, Attempt: 1}
	w := NewStatsWriter(path, id)
	if err := w.Write(&Stats{Repo: "/src/app", Issue: 7}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st Stats
	if err := json.Unmarshal(b, &st); err != nil || st.Repo != "/src/app" || st.Issue != 7 || st.RunID != id.String() || st.Attempt != 1 {
		t.Fatalf("got %+v, %v", st, err)
	}
	if _, err := time.Parse(time.RFC3339, st.T); err != nil {
		t.Fatalf("t = %q: %v", st.T, err)
	}
}

func TestFollowUpReason(t *testing.T) {
	for _, tc := range []struct {
		c    Ctx
		exit Exit
		want bool
	}{
		{Ctx{}, SplitExit, true},
		{Ctx{Partial: true}, Ready, true},
		{Ctx{}, Ready, false},
		{Ctx{Rounds: maxExecute}, GaveUp, true},
		{Ctx{}, GaveUp, false},
		{Ctx{Partial: true}, Stopped, false},
	} {
		r := &Run{Ctx: &tc.c, Rounds: tc.c.Rounds}
		if got := followUpReason(r, tc.exit) != ""; got != tc.want {
			t.Errorf("followUpReason(%+v, %s) set = %v, want %v", tc.c, tc.exit, got, tc.want)
		}
	}
}

func TestFollowUpBodyFallsBackToRawNotes(t *testing.T) {
	c := &Ctx{Scratch: t.TempDir(), Summary: "did a", Evidence: "open b", RunBudget: 1, CostUnknown: 1} // over budget: no session runs
	p := defaultProfile("pi")
	p.RunLimit = 1
	r := testRun(t, p, c, "")
	if got := followUpBody(r, "split"); !strings.Contains(got, "did a") || !strings.Contains(got, "open b") {
		t.Fatalf("followUpBody = %q", got)
	}
}

func TestEnqueueGroupsABatch(t *testing.T) {
	r := &Runner{working: true} // no loop: jobs stay queued
	r.Enqueue([]Job{{Issue: 5}, {Issue: 6}})
	r.Enqueue([]Job{{Issue: 6}, {Issue: 7}}) // added while the first batch waits: same batch
	if got := r.Snapshot()["batch"].([]int); !slices.Equal(got, []int{5, 6, 7}) {
		t.Fatalf("batch = %v", got)
	}
	r.queue = nil // everything finished
	r.Enqueue([]Job{{Issue: 9}})
	if got := r.Snapshot()["batch"].([]int); !slices.Equal(got, []int{9}) {
		t.Fatalf("new batch = %v", got)
	}
}

func TestPartialPRNamesItsFollowUpSubIssue(t *testing.T) {
	useProfile(t, defaultProfile("pi"))
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
printf '%s|' "$@" >> "`+log+`"; echo >> "`+log+`"
case "$1 $2" in
  "issue create") echo 'https://github.com/example/repo/issues/77';;
  "api repos/{owner}/{repo}/issues/77") echo 9001;;
esac
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_EPIC", "")          // no epic: the follow-up is still filed
	t.Setenv("OPENCODE_API_KEY", "") // no duplicate check, so no call to the real Jev
	c := &Ctx{Repo: dir, Scratch: dir, Issue: 5, Title: "t", Level: levelPR, Partial: true, PR: "42", RunBudget: 1, CostUnknown: 1}
	followUp(testRun(t, defaultProfile("pi"), c, ""), Ready)
	b, _ := os.ReadFile(log)
	got := string(b)
	for _, want := range []string{"Created by: PR #42, which delivers part of #5", "issues/5/sub_issues|-F|sub_issue_id=9001|", "pr|comment|42|--body|This PR delivers part of #5. The remaining work is in #77, a new sub-issue of #5."} {
		if !strings.Contains(got, want) {
			t.Fatalf("gh calls lack %q:\n%s", want, got)
		}
	}
}

func TestSplitCommentsOnTheIssueInsteadOfFilingACopy(t *testing.T) {
	useProfile(t, defaultProfile("pi"))
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
printf '%s|' "$@" >> "`+log+`"; echo >> "`+log+`"
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Ctx{Repo: dir, Scratch: dir, Issue: 5, Title: "t", Level: levelPR, Feedback: "Planner's breakdown:\n- piece one", RunBudget: 1, CostUnknown: 1}
	followUp(testRun(t, defaultProfile("pi"), c, ""), SplitExit)
	b, _ := os.ReadFile(log)
	got := string(b)
	if strings.Contains(got, "issue|create") || !strings.Contains(got, "issue|comment|5|") || !strings.Contains(got, "piece one") {
		t.Fatalf("a split must comment its breakdown on #5 and file nothing:\n%s", got)
	}
}

func TestPassReviewWithRemainingWorkMarksPartial(t *testing.T) {
	dir := newCheckRepo(t, map[string]string{"a.txt": "x\n"})
	bin, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(bin, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_STATS", filepath.Join(bin, "stats.jsonl"))
	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit = 1, 5
	cost := 0.1
	for _, tc := range []struct {
		result          string
		executorPartial bool
		want            Out
		partial         bool
	}{
		{`{"verdict":"PASS","reasons":["ok"],"remaining":["read the copy-gate bounds"]}`, true, Pass, true},
		// An executor "partial" must never be silently cleared by a PASS with no remaining list.
		{`{"verdict":"PASS","reasons":["ok"],"remaining":[]}`, true, Invalid, true},
		{`{"verdict":"PASS","reasons":["ok"]}`, true, Invalid, true},
		// A reviewer can still add remaining work after a "done" executor, and none after done.
		{`{"verdict":"PASS","reasons":["ok"],"remaining":["extra"]}`, false, Pass, true},
		{`{"verdict":"PASS","reasons":["ok"],"remaining":[]}`, false, Pass, false},
		{`{"verdict":"PASS","reasons":["ok"]}`, false, Pass, false},
	} {
		t.Setenv("SM_TEST_STDOUT", piOutput(t, tc.result, &cost))
		c := &Ctx{Repo: dir, Scratch: scratch, RunBudget: 5, Partial: tc.executorPartial}
		r := testRun(t, p, c, filepath.Join(bin, "stats.jsonl"))
		if tc.want == Pass {
			r.Record.CandidateTree = testGit(t, dir, "write-tree")
		}
		if got := review(r); got != tc.want {
			t.Fatalf("%s: review = %v, want %v", tc.result, got, tc.want)
		}
		if c.Partial != tc.partial || (tc.partial && tc.executorPartial && tc.want == Pass && !strings.Contains(c.Feedback, "copy-gate bounds")) {
			t.Fatalf("%s: Partial=%v Feedback=%q", tc.result, c.Partial, c.Feedback)
		}
		if tc.want == Invalid && (c.rejected == "" || c.Partial != true) {
			t.Fatalf("%s: rejection not reported or Partial cleared: rejected=%q Partial=%v", tc.result, c.rejected, c.Partial)
		}
		if tc.partial && followUpReason(r, Ready) == "" {
			t.Fatal("a partial PASS must need a follow-up")
		}
	}
}

func TestReviewVerdictFeedbackAndPartial(t *testing.T) {
	c := &Ctx{Partial: true}
	r := &Run{Ctx: c}
	if got := applyReviewResult(r, "PASS", []string{"ok"}, nil); got != Invalid || !c.Partial || c.rejected == "" {
		t.Fatalf("partial PASS without remaining = %v, Partial=%v, rejected=%q", got, c.Partial, c.rejected)
	}
	c = &Ctx{}
	r = &Run{Ctx: c}
	if got := applyReviewResult(r, "SPLIT", []string{"too big", "two parts"}, nil); got != Split || !strings.Contains(c.Feedback, "too big") || !strings.Contains(c.Feedback, "two parts") {
		t.Fatalf("SPLIT = %v, Feedback=%q", got, c.Feedback)
	}
	c = &Ctx{}
	r = &Run{Ctx: c}
	if got := applyReviewResult(r, "PASS", []string{"ok"}, []string{"still open"}); got != Pass || !c.Partial || !strings.Contains(c.Feedback, "still open") {
		t.Fatalf("PASS with remaining = %v, Partial=%v, Feedback=%q", got, c.Partial, c.Feedback)
	}
}

func TestValidatePlanResultAndSchema(t *testing.T) {
	units := func(n int) []Unit {
		out := make([]Unit, n)
		for i := range out {
			out[i] = Unit{ID: "u" + strconv.Itoa(i), Title: "t", Points: []string{"p"}}
		}
		return out
	}
	for name, tc := range map[string]struct {
		r   planResult
		bad bool
	}{
		"valid":         {planResult{Files: []string{"main.go"}, Units: units(2)}, false},
		"empty files":   {planResult{Files: nil}, true},
		"empty unit id": {planResult{Files: []string{"a"}, Units: []Unit{{ID: " "}}}, true},
		"duplicate id":  {planResult{Files: []string{"a"}, Units: []Unit{{ID: "a"}, {ID: "a"}}}, true},
		"too many":      {planResult{Files: []string{"a"}, Units: units(maxUnits + 1)}, true},
		"bad proposal":  {planResult{Files: []string{"a"}, IssuePlan: &WorkPlan{ID: "p", Items: []WorkItem{{ID: "i", Title: "t", Kind: "unknown"}}}}, true},
	} {
		if err := validatePlanResult(&tc.r); (err != nil) != tc.bad {
			t.Errorf("%s: validatePlanResult = %v, bad=%v", name, err, tc.bad)
		}
	}
	// The JSON schema itself rejects empty files and too many units before decoding.
	raw := func(files string, units int) string {
		us := make([]string, units)
		for i := range us {
			us[i] = `{"id":"u` + fmt.Sprint(i) + `","title":"t","points":[]}`
		}
		return `{"status":"plan","objective":"x","points":[],"points_derived":false,"files":` + files +
			`,"verification":"default","needs_investigation":false,"fits_one_pr":true,"units":[` + strings.Join(us, ",") + `]}`
	}
	if err := validateResult([]byte(raw(`[]`, 0)), steps[Plan].Schema, new(any)); err == nil {
		t.Fatal("schema accepted empty files")
	}
	if err := validateResult([]byte(raw(`["a"]`, maxUnits+1)), steps[Plan].Schema, new(any)); err == nil {
		t.Fatal("schema accepted over the unit cap")
	}
	if err := validateResult([]byte(raw(`["a"]`, 1)), steps[Plan].Schema, new(any)); err != nil {
		t.Fatalf("schema rejected a valid plan: %v", err)
	}
}

func TestRePlanClearsStaleStateAndValidationKeepsCtx(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_STATS", filepath.Join(dir, "stats.jsonl"))
	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit = 1, 5
	cost := 0.1

	// A semantic failure must be rejected, set c.rejected and leave Ctx untouched.
	bad := `{"status":"plan","objective":"new","points":[],"points_derived":false,"files":[],"verification":"default","needs_investigation":false,"fits_one_pr":true,"units":[]}`
	t.Setenv("SM_TEST_STDOUT", piOutput(t, bad, &cost))
	c := &Ctx{Repo: dir, Scratch: scratch, RunBudget: 5, Rounds: 1, Objective: "old", Files: []string{"old.go"},
		Evidence: "keep evidence", Handoff: "keep handoff", LastRevise: "keep revise", UnitIdx: 3, BlockedUnits: 2}
	r := testRun(t, p, c, filepath.Join(dir, "stats.jsonl"))
	r.Rounds = 1
	if got := plan(r); got != Invalid {
		t.Fatalf("empty-files plan = %v, want invalid", got)
	}
	if c.rejected == "" || c.Objective != "old" || len(c.Files) != 1 || c.Evidence != "keep evidence" ||
		c.Handoff != "keep handoff" || c.LastRevise != "keep revise" || c.UnitIdx != 3 || c.BlockedUnits != 2 {
		t.Fatalf("invalid plan mutated Ctx or did not reject: %+v", c)
	}

	// A valid re-plan clears stale evidence, handoff and revise notes.
	good := `{"status":"plan","objective":"new","points":["p"],"points_derived":false,"files":["new.go"],"verification":"default","needs_investigation":false,"fits_one_pr":true,"units":[]}`
	t.Setenv("SM_TEST_STDOUT", piOutput(t, good, &cost))
	c.rejected = ""
	c.Summary = "blocked because x"
	if got := plan(r); got != Direct {
		t.Fatalf("re-plan = %v, want direct", got)
	}
	if c.Objective != "new" || len(c.Files) != 1 || c.Files[0] != "new.go" || c.UnitIdx != 0 || c.BlockedUnits != 0 ||
		c.Evidence != "" || c.Handoff != "" || c.LastRevise != "" || !strings.Contains(c.Feedback, "re-planned") {
		t.Fatalf("re-plan did not reset stale state: %+v", c)
	}
}

func TestInvestigateUnitIndexBounds(t *testing.T) {
	for _, idx := range []int{-1, 1, 5} {
		c := &Ctx{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 1, Units: []Unit{{ID: "a", Title: "t"}}, UnitIdx: idx}
		if got := investigate(testRun(t, defaultProfile("pi"), c, "")); got != Blocked {
			t.Fatalf("UnitIdx %d = %v, want blocked", idx, got)
		}
	}
}

func TestCheckFailsClosedWithoutFiles(t *testing.T) {
	c := &Ctx{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 1}
	if got := check(testRun(t, defaultProfile("pi"), c, "")); got != Fail || !strings.Contains(c.Feedback, "no files") {
		t.Fatalf("empty Files check = %v, Feedback=%q", got, c.Feedback)
	}
}

func newCheckRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	testGit(t, repo, "init", "-q", "-b", "main")
	testGit(t, repo, "config", "user.name", "test")
	testGit(t, repo, "config", "user.email", "test@example.com")
	for name, body := range files {
		writeFile(t, filepath.Join(repo, name), body, 0o644)
	}
	testGit(t, repo, "add", "-A")
	testGit(t, repo, "commit", "-qm", "base")
	return repo
}

func TestScopeGateChecksBothSidesOfRename(t *testing.T) {
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	for name, tc := range map[string]struct {
		files []string
		bad   string
	}{
		"destination only": {[]string{"new.txt"}, "old.txt"},
		"source only":      {[]string{"old.txt"}, "new.txt"},
	} {
		repo := newCheckRepo(t, map[string]string{"old.txt": "content\n"})
		testGit(t, repo, "mv", "old.txt", "new.txt")
		c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Files: tc.files}
		if got := check(testRun(t, p, c, "")); got != Fail || !strings.Contains(c.Feedback, tc.bad) {
			t.Fatalf("%s: check = %v, Feedback=%q", name, got, c.Feedback)
		}
	}
	repo := newCheckRepo(t, map[string]string{"old.txt": "content\n"})
	testGit(t, repo, "mv", "old.txt", "new.txt")
	c := &Ctx{Repo: repo, Scratch: t.TempDir(), Issue: 1, Files: []string{"old.txt", "new.txt"}}
	if got := check(testRun(t, p, c, "")); got != Pass {
		t.Fatalf("both rename paths in scope: check = %v, Feedback=%q", got, c.Feedback)
	}
}

func TestFormatterOutOfScopeEditsAreRevertedAndReported(t *testing.T) {
	repo := newCheckRepo(t, map[string]string{"allowed.txt": "original\n", "other.txt": "untouched\n"})
	p := defaultProfile("pi")
	p.Checks = []string{"true"}
	p.Format = "printf 'reformatted\\n' > other.txt"
	scratch := t.TempDir()
	c := &Ctx{Repo: repo, Scratch: scratch, Issue: 1, Files: []string{"allowed.txt"}}
	if got := check(testRun(t, p, c, "")); got != Pass {
		t.Fatalf("formatter out-of-scope edit looped/fail: %v: %s", got, c.Feedback)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "other.txt")); strings.TrimSpace(string(b)) != "untouched" {
		t.Fatalf("formatter's out-of-scope edit was not reverted: %q", b)
	}
	if !strings.Contains(c.Feedback, "formatter changed files outside") || !strings.Contains(c.Feedback, "other.txt") {
		t.Fatalf("formatter edit not reported distinctly: %q", c.Feedback)
	}
	ev, _ := os.ReadFile(filepath.Join(scratch, "events.jsonl"))
	if !strings.Contains(string(ev), `"event":"formatter-out-of-scope"`) {
		t.Fatalf("formatter-out-of-scope event missing: %s", ev)
	}
}

func TestFollowUpReasonUsesActualExecuteRounds(t *testing.T) {
	r := &Run{Ctx: &Ctx{}, Rounds: maxExecute + 1}
	if got := followUpReason(r, GaveUp); !strings.Contains(got, "4 execute rounds without a PASS") {
		t.Fatalf("followUpReason = %q", got)
	}
}

func TestConflictMarkerExprCoversAllMarkers(t *testing.T) {
	for _, line := range []string{"<<<<<<< HEAD", "=======", "=======\r", "||||||| base", ">>>>>>> branch"} {
		if !regexp.MustCompile(conflictMarkerExpr).MatchString(line) {
			t.Errorf("conflict marker %q not matched", line)
		}
	}
	for _, line := range []string{"========", "a =======", "||||||", "<<<<<<<x"} {
		if regexp.MustCompile(conflictMarkerExpr).MatchString(line) {
			t.Errorf("non-marker line %q matched", line)
		}
	}
}

func TestOutOfGraphBudgetGating(t *testing.T) {
	p := defaultProfile("pi")
	p.RunLimit = 1
	scratch := t.TempDir()
	c := &Ctx{Repo: scratch, Scratch: scratch, Issue: 1, Summary: "did a", Evidence: "open b", RunBudget: 1, Cost: 1}
	r := testRun(t, p, c, "")
	if got := followUpBody(r, "split"); !strings.Contains(got, "did a") || !strings.Contains(got, "open b") {
		t.Fatalf("over-budget followUpBody = %q", got)
	}
	ev, _ := os.ReadFile(filepath.Join(scratch, "events.jsonl"))
	if !strings.Contains(string(ev), `"before":"summarize"`) {
		t.Fatalf("followUpBody did not gate on budget: %s", ev)
	}
}

func TestPiAgentCancellationAndPreSpawnBudget(t *testing.T) {
	p := defaultProfile("pi")
	p.RunLimit = 1
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Ctx{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 1, RunBudget: 1, Cost: 0}
	r := testRun(t, p, c, "")
	r.Root = cancelled
	if got := agent(r, Review, "review", new(any)); got != Cancelled {
		t.Fatalf("cancelled agent = %v, want cancelled", got)
	}
	for _, tc := range []*Ctx{
		{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 1, RunBudget: 1, Cost: 1},
		{Repo: t.TempDir(), Scratch: t.TempDir(), Issue: 1, RunBudget: 1, CostUnknown: 1},
	} {
		r2 := testRun(t, p, tc, "")
		if got := agent(r2, Review, "review", new(any)); got != OverBudget {
			t.Fatalf("pre-spawn over-budget agent = %v, want over-budget", got)
		}
	}
	if n := next(Review, Cancelled, [numStates]int{}); n.Exit != Stopped {
		t.Fatalf("Cancelled transition = %+v, want stopped", n)
	}
}

func TestDiagnosis(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"exit":"errored"}`+"\n"), 0o644)
	// a second click while an audit runs starts no second session
	diagnosing.Store(dir, true)
	if _, err := diagnoseRun(context.Background(), dir, dir, "errored", settings); err == nil {
		t.Fatal("a second audit of the same run started")
	}
	diagnosing.Delete(dir)
	// the audit uses the agent the run recorded last, not the server's default
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte("{\"provider\":\"pi\"}\nnot json\n{\"exit\":\"errored\",\"provider\":\"pi\"}\n"), 0o644)
	if p := runProvider(dir); p != "pi" {
		t.Fatalf("runProvider = %q, want pi", p)
	}
	// a diagnosis on disk shows on the board, and one already filed is not filed again (no gh call)
	os.WriteFile(filepath.Join(dir, "diagnosis.json"), []byte(`{"exit":"errored","kind":"bug","title":"t","cause":"c","fix":"f","body":"b","issue":"https://x/issues/3"}`), 0o644)
	if rs, _ := readRun(dir, time.Now()); rs.Diagnosis == nil || rs.Diagnosis.Kind != "bug" {
		t.Fatalf("readRun diagnosis = %+v", rs.Diagnosis)
	}
	if url, err := fileDiagnosis(context.Background(), settings, dir, "/nonexistent", 1); err != nil || url != "https://x/issues/3" {
		t.Fatalf("fileDiagnosis = %q, %v", url, err)
	}
}

func TestAuditFailure(t *testing.T) {
	out := `{"event":"invalid-result","err":"invalid character '` + "`" + `' looking for beginning of value","t":"x"}
{"event":"agent","stats":{"outcome":"invalid","bash_commands":{"cat":1,"grep":1,"head":1,"ls":3,"mount":1,"tail":1}},"t":"x"}
the auditor session ended invalid
`
	if got := auditFailure(out); !strings.HasPrefix(got, "the auditor session ended invalid: invalid character") {
		t.Fatalf("auditFailure = %q", got)
	}
	if got := auditFailure("exec: no such file\n"); got != "exec: no such file" {
		t.Fatalf("auditFailure = %q", got)
	}
}
