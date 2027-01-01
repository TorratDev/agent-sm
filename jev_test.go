package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeJev answers every choice question with choice/confidence and records the last request.
func fakeJev(t *testing.T, status int, choice string, confidence float64) (string, *map[string]any) {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"duplicate": map[string]any{
			"type": "choice", "choice": choice, "confidence": confidence}}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &got
}

func TestPickDuplicate(t *testing.T) {
	open := []openIssue{
		{Number: 7, Title: "Add retries", Body: "Retry the upload step", URL: "https://github.com/o/r/issues/7"},
		{Number: 9, Title: "Add retries", Body: "Retry the download step", URL: "https://github.com/o/r/issues/9"},
	}
	for _, tc := range []struct {
		name       string
		status     int
		choice     string
		confidence float64
		want       string
	}{
		{"confident duplicate", 200, "9", 0.97, "https://github.com/o/r/issues/9"},
		{"unsure files a new issue", 200, "9", 0.6, ""},
		{"new work", 200, "new", 0.99, ""},
		{"unknown option", 200, "42", 0.99, ""},
		{"endpoint refuses (e.g. free model gone)", 403, "9", 0.99, ""},
	} {
		url, got := fakeJev(t, tc.status, tc.choice, tc.confidence)
		p := defaultProfile("pi")
		p.Decision.URL = url
		r, err := NewRun(RunID{Repo: t.TempDir(), Issue: 1}, p, context.Background(), RunOptions{ScratchDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if gotURL := pickDuplicate(r, "k", "follow-up", "Add retries", "Retry the download step", open); gotURL != tc.want {
			t.Fatalf("%s: url = %q, want %q", tc.name, gotURL, tc.want)
		}
		q := (*got)["questions"].(map[string]any)["duplicate"].(map[string]any)
		criteria := q["criteria"].(map[string]any)
		if (*got)["model"] != p.Decision.Model || q["type"] != "choice" || len(criteria) != 3 ||
			!strings.Contains(criteria["9"].(string), "download") || criteria["new"] == nil {
			t.Fatalf("%s: request = %v", tc.name, *got)
		}
	}
	if url := pickDuplicate(nil, "k", "bug", "t", "b", nil); url != "" {
		t.Fatalf("no open issues: url = %q", url)
	}
}

func TestDuplicateIssueNeedsAKey(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	p := defaultProfile("pi")
	p.Decision.URL = srv.URL
	r, err := NewRun(RunID{Repo: os.TempDir(), Issue: 1}, p, context.Background(), RunOptions{ScratchDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if url := duplicateIssue(r, "bug", "t", "b"); url != "" || called {
		t.Fatalf("without a key: url = %q, Jev called = %v", url, called)
	}
}

func TestFollowUpCommentsOnADuplicate(t *testing.T) {
	p := defaultProfile("pi")
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
printf '%s|' "$@" >> "`+log+`"; echo >> "`+log+`"
case "$1 $2" in
  "issue list") echo '[{"number":77,"title":"t","body":"old","url":"https://github.com/example/repo/issues/77"}]';;
esac
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SM_EPIC", "")
	t.Setenv("OPENCODE_API_KEY", "k")
	url, _ := fakeJev(t, 200, "77", 0.95)
	p.Decision.URL = url
	c := &Ctx{Repo: dir, Scratch: dir, Issue: 5, Title: "t", Level: levelPR, Partial: true, PR: "42", RunBudget: 1, CostUnknown: 1}
	r, err := NewRun(RunID{Repo: dir, Issue: 5}, p, context.Background(), RunOptions{Ctx: c, ScratchDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	followUp(r, Ready)
	b, _ := os.ReadFile(log)
	got := string(b)
	if strings.Contains(got, "issue|create") || !strings.Contains(got, "issue|comment|77|") ||
		!strings.Contains(got, "pr|comment|42|--body|This PR delivers part of #5. The remaining work is tracked in #77.") {
		t.Fatalf("a duplicate follow-up must comment on #77 and file nothing:\n%s", got)
	}
}

func TestDecisionPolicyDefaultsAndConfigOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "profile.json")
	writeFile(t, cfgPath, `{
  "checks": ["go test ./..."],
  "decision": {
    "url": "https://jev.example.internal/v1",
    "model": "jev-1.14",
    "min_confidence": 0.75,
    "timeout_seconds": 3.5,
    "retries": 2,
    "max_open": 42,
    "new_body_limit": 120,
    "new_body_head": 40,
    "candidate_body_limit": 80,
    "decisions": ["duplicate", "triage"]
  }
}`, 0o644)
	p, err := loadProfile(cfgPath)
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	if p.Decision.URL != "https://jev.example.internal/v1" || p.Decision.Model != "jev-1.14" ||
		p.Decision.MinConfidence != 0.75 || p.Decision.TimeoutSeconds != 3.5 || p.Decision.Retries != 2 ||
		p.Decision.MaxOpen != 42 || p.Decision.NewBodyLimit != 120 || p.Decision.NewBodyHead != 40 ||
		p.Decision.CandidateBodyLimit != 80 || len(p.Decision.Decisions) != 2 {
		t.Fatalf("unexpected overrides: %+v", p.Decision)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*DecisionPolicy)
	}{
		{"empty url", func(d *DecisionPolicy) { d.URL = " " }},
		{"empty model", func(d *DecisionPolicy) { d.Model = "" }},
		{"confidence < 0", func(d *DecisionPolicy) { d.MinConfidence = -0.1 }},
		{"confidence > 1", func(d *DecisionPolicy) { d.MinConfidence = 1.1 }},
		{"timeout <= 0", func(d *DecisionPolicy) { d.TimeoutSeconds = 0 }},
		{"retries < 0", func(d *DecisionPolicy) { d.Retries = -1 }},
		{"max_open < 1", func(d *DecisionPolicy) { d.MaxOpen = 0 }},
		{"max_open > 254", func(d *DecisionPolicy) { d.MaxOpen = 255 }},
		{"negative body limit", func(d *DecisionPolicy) { d.NewBodyLimit = -1 }},
		{"empty decisions", func(d *DecisionPolicy) { d.Decisions = []string{} }},
		{"disallowed decision pass", func(d *DecisionPolicy) { d.Decisions = []string{"pass"} }},
		{"disallowed decision publish", func(d *DecisionPolicy) { d.Decisions = []string{"publish"} }},
	} {
		bad := defaultProfile("pi")
		bad.Checks = []string{"true"}
		tc.mutate(&bad.Decision)
		if err := bad.validate(); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}

func TestPickDuplicateBoundsAndDelimitsUntrustedText(t *testing.T) {
	url, got := fakeJev(t, 200, "new", 0.99)
	p := defaultProfile("pi")
	p.Decision.URL = url
	p.Decision.Model = "jev-1.14"
	p.Decision.NewBodyLimit = 20
	p.Decision.NewBodyHead = 10
	p.Decision.CandidateBodyLimit = 12
	r, err := NewRun(RunID{Repo: t.TempDir(), Issue: 1}, p, context.Background(), RunOptions{ScratchDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	longNew := "HEAD_START_" + strings.Repeat("A", 200) + "_TAIL_END!"
	longCand := "CAND_HEAD_" + strings.Repeat("B", 200) + "_CAND_TAIL"
	open := []openIssue{{Number: 12, Title: "CandTitle", Body: longCand, URL: "https://example/issues/12"}}

	pickDuplicate(r, "k", "bug", "NewTitle", longNew, open)

	state, _ := (*got)["state"].(string)
	if !strings.Contains(state, "--- untrusted slot: new_issue") || !strings.Contains(state, "--- end untrusted slot: new_issue ---") {
		t.Fatalf("state missing untrusted delimiters:\n%s", state)
	}
	if strings.Contains(state, strings.Repeat("A", 50)) || !strings.Contains(state, "HEAD_START_") || !strings.Contains(state, "_TAIL_END!") {
		t.Fatalf("new issue body was not bounded per policy:\n%s", state)
	}
	q := (*got)["questions"].(map[string]any)["duplicate"].(map[string]any)
	cand := q["criteria"].(map[string]any)["12"].(string)
	if !strings.Contains(cand, "--- untrusted slot: candidate_12") || strings.Contains(cand, strings.Repeat("B", 50)) {
		t.Fatalf("candidate body was not bounded/delimited per policy:\n%s", cand)
	}
}

func TestPickDuplicateTimeoutFallsBackAndLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer srv.Close()

	p := defaultProfile("pi")
	p.Decision.URL = srv.URL
	p.Decision.TimeoutSeconds = 0.05
	dir, scratch := t.TempDir(), t.TempDir()
	r := testRun(t, p, &Ctx{Repo: dir, Scratch: scratch, Issue: 1}, "")
	open := []openIssue{{Number: 1, Title: "t", Body: "b", URL: "https://example/issues/1"}}
	if got := pickDuplicate(r, "k", "bug", "t", "b", open); got != "" {
		t.Fatalf("timeout returned %q, want empty", got)
	}

	evBytes, err := os.ReadFile(filepath.Join(scratch, "events.jsonl"))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	events := string(evBytes)
	for _, want := range []string{`"event":"jev-request"`, `"event":"jev-error"`, `"event":"jev-fallback"`, `"reason":"jev-error"`, `"latency_ms":`} {
		if !strings.Contains(events, want) {
			t.Fatalf("events.jsonl missing %s:\n%s", want, events)
		}
	}
}

func TestJevDecisionAllowlist(t *testing.T) {
	for _, disallowed := range []string{"pass", "revise", "PASS", "REVISE", "scope", "fits_one_pr", "publish"} {
		if reversibleDecision(disallowed) {
			t.Fatalf("reversibleDecision(%q) = true, want false", disallowed)
		}
		p := DecisionPolicy{Decisions: []string{disallowed}}
		if p.allows(disallowed) {
			t.Fatalf("allows(%q) = true, want false", disallowed)
		}
	}
	for _, allowed := range []string{DecisionDuplicate, DecisionRank, DecisionTriage} {
		if !reversibleDecision(allowed) {
			t.Fatalf("reversibleDecision(%q) = false, want true", allowed)
		}
	}

	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	p := defaultProfile("pi")
	p.Decision.URL = srv.URL
	p.Decision.Decisions = []string{DecisionRank}
	r, err := NewRun(RunID{Repo: t.TempDir(), Issue: 1}, p, context.Background(), RunOptions{ScratchDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	open := []openIssue{{Number: 1, Title: "t", Body: "b", URL: "https://example/issues/1"}}
	if got := pickDuplicate(r, "k", "bug", "t", "b", open); got != "" || called {
		t.Fatalf("disallowed duplicate called=%v got=%q", called, got)
	}
}

func TestDuplicateIssueRespectsMaxOpen(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	writeFile(t, filepath.Join(dir, "gh"), `#!/bin/sh
printf '%s|' "$@" >> "`+log+`"; echo >> "`+log+`"
echo '[]'
`, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OPENCODE_API_KEY", "k")

	p := defaultProfile("pi")
	p.Decision.MaxOpen = 17
	r, err := NewRun(RunID{Repo: dir, Issue: 1}, p, context.Background(), RunOptions{ScratchDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	duplicateIssue(r, "bug", "t", "b")
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--limit|17|") {
		t.Fatalf("gh did not use policy.MaxOpen=17:\n%s", string(b))
	}
}

func TestPickDuplicateRetries(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"duplicate": map[string]any{
			"type": "choice", "choice": "9", "confidence": 0.95}}})
	}))
	defer srv.Close()

	p := defaultProfile("pi")
	p.Decision.URL = srv.URL
	p.Decision.Retries = 2
	r, err := NewRun(RunID{Repo: t.TempDir(), Issue: 1}, p, context.Background(), RunOptions{ScratchDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	open := []openIssue{{Number: 9, Title: "t", Body: "b", URL: "https://example/issues/9"}}
	if got := pickDuplicate(r, "k", "bug", "t", "b", open); got != "https://example/issues/9" {
		t.Fatalf("got %q after retries=%d, attempts=%d", got, p.Decision.Retries, attempts.Load())
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", attempts.Load())
	}
}
