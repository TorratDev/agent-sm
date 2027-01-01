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

// piOutput is the JSONL `pi --mode json` prints for one assistant answer costing cost USD.
func piOutput(t *testing.T, result string, cost *float64) string {
	t.Helper()
	msg := map[string]any{"role": "assistant", "stopReason": "stop",
		"content": []map[string]any{{"type": "text", "text": result}},
		"usage":   map[string]any{"cost": map[string]any{"total": *cost}}}
	var b strings.Builder
	for _, ev := range []map[string]any{
		{"type": "session", "id": "test-session"},
		{"type": "agent_start"},
		{"type": "turn_end", "message": msg},
		{"type": "agent_end"},
	} {
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestPiArgsGiveOnlyEditStepsWriteTools(t *testing.T) {
	read := strings.Join(piArgs(Plan, "opencode-go/glm-5.3-flash", "s.md", "p.md"), " ")
	if !strings.Contains(read, "--tools read,grep,find,ls,bash ") || strings.Contains(read, "edit") {
		t.Fatalf("read-only step args: %s", read)
	}
	if !strings.Contains(read, "--model opencode-go/glm-5.3-flash") || !strings.HasSuffix(read, "@p.md") {
		t.Fatalf("model or message missing: %s", read)
	}
	edit := strings.Join(piArgs(Execute, piWorkModel, "s.md", "p.md"), " ")
	if !strings.Contains(edit, "--tools read,grep,find,ls,bash,edit,write ") {
		t.Fatalf("edit step args: %s", edit)
	}
}

// Concurrent runs must not refresh the shared OAuth token at the same time.
func TestPiAuthSerializesOAuthRefresh(t *testing.T) {
	bin, lock, overlap := t.TempDir(), filepath.Join(t.TempDir(), "lock"), filepath.Join(t.TempDir(), "overlap")
	writeFile(t, filepath.Join(bin, "pi"), `#!/bin/sh
case "$2" in
check) echo '{"status":"ready","provider":"p","authType":"oauth"}' ;;
print-bearer-token)
  if ! mkdir "$SM_TEST_LOCK" 2>/dev/null; then echo overlap > "$SM_TEST_OVERLAP"; fi
  sleep 0.1
  rmdir "$SM_TEST_LOCK" 2>/dev/null || true
  ;;
esac
`, 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_TEST_LOCK", lock)
	t.Setenv("SM_TEST_OVERLAP", overlap)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- piAuth(context.Background(), "m", 60)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(overlap); err == nil {
		t.Fatalf("concurrent OAuth refreshes overlapped: %s", b)
	}
}

func TestPiAgentReadsResultAndCost(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_STATS", filepath.Join(dir, "stats.jsonl"))
	p := defaultProfile("pi")
	p.SessionLimit, p.RunLimit = 1, 5
	useProfile(t, p)
	oldEvents := eventsPath
	eventsPath = filepath.Join(scratch, "events.jsonl")
	t.Cleanup(func() { eventsPath = oldEvents })

	cost := 0.25
	t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"verdict":"PASS","reasons":["ok"]}`, &cost))
	var r struct {
		Verdict string
		Reasons []string
	}
	c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1}
	if got := agent(c, Review, "review", &r); got != Ok || r.Verdict != "PASS" {
		t.Fatalf("agent = %v, verdict %q", got, r.Verdict)
	}
	if c.Cost != cost {
		t.Fatalf("cost = %v, want %v", c.Cost, cost)
	}
}

func TestPiAgentWithOutOfRangeUnitIndex(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(dir, "pi"), "#!/bin/sh\nprintf '%s' \"$SM_TEST_STDOUT\"\n", 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_STATS", filepath.Join(dir, "stats.jsonl"))
	cost := 0.1
	t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"status":"evidence","evidence":"found"}`, &cost))
	useProfile(t, defaultProfile("pi"))
	oldEvents := eventsPath
	eventsPath = filepath.Join(scratch, "events.jsonl")
	t.Cleanup(func() { eventsPath = oldEvents })
	c := &Ctx{Repo: dir, Scratch: scratch, Issue: 1, Units: []Unit{{ID: "only"}}, UnitIdx: 4}
	var r struct {
		Status   string
		Evidence string
	}
	if got := agent(c, Investigate, "investigate", &r); got != Ok || r.Evidence != "found" {
		t.Fatalf("out-of-range unit index: agent = %v, r=%+v", got, r)
	}
	b, err := os.ReadFile(filepath.Join(dir, "stats.jsonl"))
	if err != nil || !strings.Contains(string(b), `"unit":""`) {
		t.Fatalf("stats did not leave the unit empty: %s %v", b, err)
	}
}

func TestPiModelCatalogCoversEveryProvider(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range piModels {
		prefix, _, _ := strings.Cut(m, "/")
		seen[prefix] = true
	}
	for _, want := range []string{"anthropic", "opencode-go", "opencode", "nvidia", "github-copilot"} {
		if !seen[want] {
			t.Errorf("no %s models in the catalog", want)
		}
	}
	if !slices.Contains(piModels, piWorkModel) || !slices.Contains(piModels, piDecisionModel) {
		t.Fatal("default models are not in the catalog")
	}
}

func TestAgentRetriesUnreachableProvider(t *testing.T) {
	for _, tc := range []struct {
		err   string
		want  Out
		calls int
	}{
		{"Request timed out.: Connect Timeout Error (attempted address: opencode.ai:443, timeout: 10000ms) (UND_ERR_CONNECT_TIMEOUT)", Ok, 2},
		{"401 invalid api key", Invalid, 1},
	} {
		dir, scratch := t.TempDir(), t.TempDir()
		// The first call fails with tc.err; later calls answer.
		writeFile(t, filepath.Join(dir, "pi"), `#!/bin/sh
echo x >> "$SM_TEST_CALLS"
if [ "$(wc -l < "$SM_TEST_CALLS")" -eq 1 ]; then printf '%s' "$SM_TEST_FAIL"; else printf '%s' "$SM_TEST_STDOUT"; fi
`, 0o755)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("SM_STATS", filepath.Join(dir, "stats.jsonl"))
		t.Setenv("SM_TEST_CALLS", filepath.Join(dir, "calls"))
		fail, _ := json.Marshal(map[string]any{"type": "turn_end", "message": map[string]any{"role": "assistant", "stopReason": "error", "errorMessage": tc.err}})
		t.Setenv("SM_TEST_FAIL", string(fail)+"\n")
		cost := 0.1
		t.Setenv("SM_TEST_STDOUT", piOutput(t, `{"verdict":"PASS","reasons":[]}`, &cost))
		useProfile(t, defaultProfile("pi"))
		oldEvents, oldWaits := eventsPath, providerRetryWaits
		eventsPath, providerRetryWaits = filepath.Join(scratch, "events.jsonl"), []time.Duration{0, 0}
		t.Cleanup(func() { eventsPath, providerRetryWaits = oldEvents, oldWaits })

		got := agent(&Ctx{Repo: dir, Scratch: scratch, Issue: 1}, Review, "review", new(any))
		calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if n := strings.Count(string(calls), "\n"); got != tc.want || n != tc.calls {
			t.Fatalf("%q: agent = %v after %d calls, want %v after %d", tc.err, got, n, tc.want, tc.calls)
		}
	}
}
