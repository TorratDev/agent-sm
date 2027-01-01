package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTestRunDir(t *testing.T, root string, id RunID, events []string, exit string) string {
	t.Helper()
	dir := runScratchUnder(root, id)
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := SaveRunRecord(dir, &RunRecord{
		SchemaVersion: RunRecordSchemaVersion,
		RunID:         id.String(),
		Repo:          filepath.Clean(id.Repo),
		Issue:         id.Issue,
		Attempt:       id.Attempt,
	}); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(events, "\n")
	if content != "" {
		content += "\n"
	}
	if exit != "" {
		content += `{"t":"2026-01-01T00:05:00Z","exit":"` + exit + `","cost_usd":0.42}` + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAPIGraphV1Shape(t *testing.T) {
	mux := http.NewServeMux()
	registerRunAPI(mux, t.TempDir(), nil, Profile{}, nil, nil, func(*http.Request) bool { return true })

	for _, path := range []string{"/api/graph", "/api/v1/graph"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, rec.Code)
		}
		var body struct {
			API   string `json:"api"`
			Nodes []Node `json:"nodes"`
			Edges []Edge `json:"edges"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if len(body.Nodes) == 0 || len(body.Edges) == 0 {
			t.Fatalf("%s returned empty nodes/edges", path)
		}
		hasOffgraph := false
		for _, n := range body.Nodes {
			if n.ID == "summarize" && n.Kind == "offgraph" {
				hasOffgraph = true
			}
		}
		if !hasOffgraph {
			t.Errorf("%s missing offgraph summarize node", path)
		}
		hasLoop := false
		for _, e := range body.Edges {
			if e.From == "investigate" && e.Out == "more" && e.To == "investigate" {
				hasLoop = true
			}
		}
		if !hasLoop {
			t.Errorf("%s missing investigate->more->investigate self-loop", path)
		}
	}
}

func TestRunsV1ListPaginationAndCache(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 3; i++ {
		id := RunID{Repo: "/work/repo-a", Issue: i, Attempt: 0}
		setupTestRunDir(t, root, id, []string{
			`{"t":"2026-01-01T00:0` + string(rune('0'+i)) + `:00Z","state":"prepare","out":"ok"}`,
		}, "ready")
	}

	cache := newRunsCache()
	mux := http.NewServeMux()
	registerRunAPI(mux, root, cache, Profile{}, nil, nil, func(*http.Request) bool { return true })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs?limit=2", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var page1 struct {
		API        string       `json:"api"`
		Runs       []runSummary `json:"runs"`
		Total      int          `json:"total"`
		NextCursor string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
		t.Fatal(err)
	}
	if page1.API != "v1" || page1.Total != 3 || len(page1.Runs) != 2 || page1.NextCursor != "2" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	if cache.misses != 3 || cache.hits != 0 {
		t.Fatalf("expected 3 misses, 0 hits; got misses=%d hits=%d", cache.misses, cache.hits)
	}
	if len(cache.dirCache) != 3 {
		t.Fatalf("expected 3 dirCache entries, got %d", len(cache.dirCache))
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/runs?limit=2&cursor="+page1.NextCursor, nil)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("page2 status = %d", rec2.Code)
	}
	var page2 struct {
		Runs       []runSummary `json:"runs"`
		NextCursor string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Runs) != 1 || page2.NextCursor != "" {
		t.Fatalf("unexpected page2: %+v", page2)
	}
	if cache.hits != 3 {
		t.Fatalf("expected 3 cache hits on second call, got %d", cache.hits)
	}
}

func TestRunV1DetailAndArtifacts(t *testing.T) {
	root := t.TempDir()
	statsPath := filepath.Join(root, "stats.jsonl")
	t.Setenv("SM_STATS", statsPath)
	fgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fgDir, "init.md"), []byte("# Field guide init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prof := defaultProfile("pi")
	prof.FieldGuideDir = fgDir

	id := RunID{Repo: "/work/repo-art", Issue: 42, Attempt: 0}
	dir := setupTestRunDir(t, root, id, nil, "")
	if err := os.WriteFile(statsPath, []byte(`{"run_id":"`+id.String()+`","repo":"/work/repo-art","issue":42,"state":"plan","duration_ms":250,"cost_usd":0.15}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := testRun(t, prof, &Ctx{Repo: "/work/repo-art", Scratch: dir, Issue: 42}, statsPath)
	r.ID = id
	r.scratchDir = dir
	if _, err := ensurePromptManifest(r); err != nil {
		t.Fatal(err)
	}
	evData := strings.Join([]string{
		`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`,
		`{"event":"span_end","kind":"state","phase":"plan","duration_ms":250,"ok":true}`,
		`{"t":"2026-01-01T00:01:00Z","state":"plan","out":"direct"}`,
		`{"t":"2026-01-01T00:05:00Z","exit":"ready","cost_usd":0.42}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(evData), 0o600); err != nil {
		t.Fatal(err)
	}

	diffContent := "diff --git a/real.go b/real.go\n+real artifact diff\n"
	relDiff, diffHash, err := writeDiffArtifact(dir, "abc123def456", diffContent)
	if err != nil {
		t.Fatal(err)
	}
	recObj, err := LoadRunRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	recObj.DiffArtifact = relDiff
	recObj.DiffHash = diffHash
	if err := SaveRunRecord(dir, recObj); err != nil {
		t.Fatal(err)
	}

	ctxObj := Ctx{
		Repo:      "/secret/local/path/repo-art",
		Issue:     42,
		Title:     "Fix widget",
		Diff:      "placeholder-not-real-diff",
		Scratch:   dir,
		Ghidra:    "/secret/ghidra/proj",
		CheckFail: "secret raw failure",
		Summary:   "done",
	}
	b, _ := json.Marshal(ctxObj)
	if err := os.WriteFile(filepath.Join(dir, "ctx.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.log"), []byte("line1\nline2\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.md"), []byte("# Session summary\nAll good.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	propDir := filepath.Join(dir, "field-guide-proposals")
	if err := os.MkdirAll(propDir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	propJSON := `{"status":"proposals","summary":"add rule","proposals":[{"id":"p1","target":"rules/test.md","action":"add","rationale":"observed once","evidence":["file:session.md"],"proposed_text":"always test edge cases"}]}`
	if err := os.WriteFile(filepath.Join(propDir, "prop1.json"), []byte(propJSON), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "prop1.md"), []byte("# Proposal\n"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	tDir := filepath.Join(dir, "transcripts", "pi-plan-123")
	if err := os.MkdirAll(tDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tDir, "stdout.log"), []byte("agent stdout"), 0o600); err != nil {
		t.Fatal(err)
	}
	cDir := filepath.Join(dir, "checks-001")
	if err := os.MkdirAll(cDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cDir, "go-test.txt"), []byte("PASS"), 0o600); err != nil {
		t.Fatal(err)
	}

	authed := true
	mux := http.NewServeMux()
	registerRunAPI(mux, root, nil, prof, nil, nil, func(*http.Request) bool { return authed })
	base := "/api/v1/runs/" + id.String()

	// Detail including nodes summary and new artifact flags
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	bodyStr := rec.Body.String()
	for _, want := range []string{`"has_diff":true`, `"has_transcript":true`, `"has_session":true`, `"has_proposals":true`, `"pi-plan-123"`} {
		if !strings.Contains(bodyStr, want) {
			t.Fatalf("detail body missing %s: %s", want, bodyStr)
		}
	}
	var detailDoc struct {
		Nodes map[string]nodeSummary `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detailDoc); err != nil {
		t.Fatal(err)
	}
	planNode, ok := detailDoc.Nodes["plan"]
	if !ok || planNode.Visits != 1 || planNode.LastOutcome != "direct" || planNode.PromptTreeHash == "" || planNode.DurationMs != 250 || planNode.CostUSD != 0.15 {
		t.Fatalf("unexpected plan node summary: %+v (ok=%v)", planNode, ok)
	}

	// Diff reads verified artifact instead of ctx.Diff placeholder
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/diff", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "real artifact diff") || strings.Contains(rec.Body.String(), "placeholder-not-real-diff") {
		t.Fatalf("unexpected diff response (%d): %s", rec.Code, rec.Body.String())
	}

	// Session endpoint
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/session", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Session summary") {
		t.Fatalf("unexpected session response (%d): %s", rec.Code, rec.Body.String())
	}

	// Proposals list
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/proposals", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "prop1.json") || !strings.Contains(rec.Body.String(), "prop1.md") {
		t.Fatalf("unexpected proposals list (%d): %s", rec.Code, rec.Body.String())
	}

	// Proposals apply: unauthenticated -> 403, missing confirm -> 400, valid -> 200 and writes file
	authed = false
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"/proposals/prop1.json/apply", strings.NewReader(`{"confirm":true}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthed proposal apply = %d, want 403", rec.Code)
	}
	authed = true
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"/proposals/prop1.json/apply", strings.NewReader(`{"confirm":false}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed proposal apply = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"/proposals/..%2Fevil.json/apply", strings.NewReader(`{"confirm":true}`)))
	if rec.Code == http.StatusOK {
		t.Fatalf("traversal proposal apply should fail, got 200")
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"/proposals/prop1.json/apply", strings.NewReader(`{"confirm":true}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"applied":true`) {
		t.Fatalf("valid proposal apply = %d: %s", rec.Code, rec.Body.String())
	}
	if applied, err := os.ReadFile(filepath.Join(fgDir, "rules", "test.md")); err != nil || !strings.Contains(string(applied), "always test edge cases") {
		t.Fatalf("applied field guide file mismatch: err=%v content=%q", err, string(applied))
	}

	// Tampered diff artifact fails integrity verification
	artPath := filepath.Join(dir, filepath.FromSlash(relDiff))
	_ = os.Chmod(artPath, privateFileMode)
	if err := os.WriteFile(artPath, []byte("tampered"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/diff", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("tampered diff status = %d, want 409", rec.Code)
	}

	// Log tail
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/log?tail=2", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "line3") {
		t.Fatalf("unexpected log response (%d): %s", rec.Code, rec.Body.String())
	}

	// Ctx safe projection
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/ctx", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ctx status = %d", rec.Code)
	}
	ctxBody := rec.Body.String()
	for _, forbidden := range []string{"/secret/ghidra/proj", "/secret/local/path", "secret raw failure"} {
		if strings.Contains(ctxBody, forbidden) {
			t.Errorf("ctx projection leaked %q", forbidden)
		}
	}

	// Checks
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/checks", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "go-test.txt") {
		t.Fatalf("unexpected checks response (%d): %s", rec.Code, rec.Body.String())
	}

	// Transcript list + session + traversal rejection
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/transcript", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pi-plan-123") {
		t.Fatalf("unexpected transcript list (%d): %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/transcript/pi-plan-123?file=stdout.log", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "agent stdout") {
		t.Fatalf("unexpected transcript session (%d): %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/transcript/..%2F..%2Fetc", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("expected traversal rejection, got 200")
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs/..%2Fetc", nil))
	if rec.Code == http.StatusOK {
		t.Fatalf("expected run ID traversal rejection, got 200")
	}
}

func TestRunV1EventsAfterAndSSE(t *testing.T) {
	root := t.TempDir()
	id := RunID{Repo: "/work/repo-ev", Issue: 7, Attempt: 0}
	dir := setupTestRunDir(t, root, id, []string{
		`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`,
		`{"t":"2026-01-01T00:01:00Z","state":"plan","out":"direct"}`,
	}, "ready")

	mux := http.NewServeMux()
	registerRunAPI(mux, root, nil, Profile{}, nil, nil, func(*http.Request) bool { return true })
	base := "/api/v1/runs/" + id.String()

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/events?after=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("events status = %d", rec.Code)
	}
	var evResp struct {
		Events []json.RawMessage `json:"events"`
		Next   int               `json:"next"`
		End    bool              `json:"end"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &evResp); err != nil {
		t.Fatal(err)
	}
	if len(evResp.Events) != 2 || evResp.Next != 3 || !evResp.End {
		t.Fatalf("unexpected events response: %+v", evResp)
	}

	// Honor Last-Event-ID header when after query param is omitted.
	reqLast := httptest.NewRequest(http.MethodGet, base+"/events", nil)
	reqLast.Header.Set("Last-Event-ID", "2")
	recLast := httptest.NewRecorder()
	mux.ServeHTTP(recLast, reqLast)
	if recLast.Code != http.StatusOK {
		t.Fatalf("Last-Event-ID events status = %d", recLast.Code)
	}
	var lastResp struct {
		Events []json.RawMessage `json:"events"`
		Next   int               `json:"next"`
	}
	if err := json.Unmarshal(recLast.Body.Bytes(), &lastResp); err != nil {
		t.Fatal(err)
	}
	if len(lastResp.Events) != 1 || lastResp.Next != 3 {
		t.Fatalf("expected 1 event after Last-Event-ID=2, got %+v", lastResp)
	}

	// Verify byte-offset reader ignores partial trailing line and resets on truncation.
	tailFile := filepath.Join(dir, "tail-test.jsonl")
	if err := os.WriteFile(tailFile, []byte(`{"state":"prepare","out":"ok"}`+"\n"+`{"state":"plan"`), 0o600); err != nil {
		t.Fatal(err)
	}
	evs, off, cur, _, _ := readEventsFromOffset(tailFile, 0, 0)
	if len(evs) != 1 || cur != 1 || off != int64(len(`{"state":"prepare","out":"ok"}`+"\n")) {
		t.Fatalf("partial line mishandled: len=%d cur=%d off=%d", len(evs), cur, off)
	}
	if err := os.WriteFile(tailFile, []byte(`{"exit":"ready"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evs, off, cur, exitSt, changed := readEventsFromOffset(tailFile, off, cur)
	if len(evs) != 1 || cur != 1 || exitSt != "ready" || !changed || off <= 0 {
		t.Fatalf("truncation reset mishandled: len=%d cur=%d exit=%q changed=%v off=%d", len(evs), cur, exitSt, changed, off)
	}

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+base+"/events?after=0", nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "data: ") || !strings.Contains(joined, "event: end") {
		t.Fatalf("unexpected SSE output:\n%s", joined)
	}
}

func TestRunV1CancelAuthAndMethod(t *testing.T) {
	root := t.TempDir()
	id1 := RunID{Repo: "/work/repo-c", Issue: 10, Attempt: 0}
	id2 := RunID{Repo: "/work/repo-c", Issue: 11, Attempt: 0}
	setupTestRunDir(t, root, id1, []string{`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`}, "")
	setupTestRunDir(t, root, id2, []string{`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`}, "")

	runner := &Runner{
		repo:    canonicalMainRepo("/work/repo-c"),
		cmds:    map[*Job]*exec.Cmd{},
		stopped: map[*Job]bool{},
		queue: []Job{
			{RunID: id1, Repo: "/work/repo-c", Issue: 10, Attempt: 0},
			{RunID: id2, Repo: "/work/repo-c", Issue: 11, Attempt: 0},
		},
	}

	mux := http.NewServeMux()
	authed := false
	registerRunAPI(mux, root, nil, Profile{}, nil, func(string) (*Runner, error) { return runner, nil }, func(*http.Request) bool { return authed })
	cancelURL := "/api/v1/runs/" + id1.String() + "/cancel"

	// Unauthenticated POST -> 403
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, cancelURL, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthed POST status = %d, want 403", rec.Code)
	}

	// Authenticated GET -> 405
	authed = true
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cancelURL, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET cancel status = %d, want 405", rec.Code)
	}

	// Authenticated POST -> 200 and only id1 cancelled
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, cancelURL, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cancelled":true`) {
		t.Fatalf("POST cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(runner.queue) != 1 || runner.queue[0].Issue != 11 {
		t.Fatalf("expected only issue 11 left in queue, got %+v", runner.queue)
	}

	// Second cancel -> 409 conflict
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, cancelURL, nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", rec.Code)
	}
}
