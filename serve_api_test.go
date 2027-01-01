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
	registerRunAPI(mux, t.TempDir(), nil, nil, func(*http.Request) bool { return true })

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
	registerRunAPI(mux, root, cache, nil, func(*http.Request) bool { return true })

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
	id := RunID{Repo: "/work/repo-art", Issue: 42, Attempt: 0}
	dir := setupTestRunDir(t, root, id, []string{
		`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`,
	}, "ready")

	ctxObj := Ctx{
		Repo:      "/secret/local/path/repo-art",
		Issue:     42,
		Title:     "Fix widget",
		Diff:      "diff --git a/x b/x\n+ok\n",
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

	mux := http.NewServeMux()
	registerRunAPI(mux, root, nil, nil, func(*http.Request) bool { return true })
	base := "/api/v1/runs/" + id.String()

	// Detail
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"has_diff":true`) || !strings.Contains(rec.Body.String(), `"has_transcript":true`) {
		t.Fatalf("unexpected detail body: %s", rec.Body.String())
	}

	// Diff
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+"/diff", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "diff --git") {
		t.Fatalf("unexpected diff response (%d): %s", rec.Code, rec.Body.String())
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
	setupTestRunDir(t, root, id, []string{
		`{"t":"2026-01-01T00:00:00Z","state":"prepare","out":"ok"}`,
		`{"t":"2026-01-01T00:01:00Z","state":"plan","out":"direct"}`,
	}, "ready")

	mux := http.NewServeMux()
	registerRunAPI(mux, root, nil, nil, func(*http.Request) bool { return true })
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
	registerRunAPI(mux, root, nil, func(string) (*Runner, error) { return runner, nil }, func(*http.Request) bool { return authed })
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
