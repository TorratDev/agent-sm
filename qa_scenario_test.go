package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixtureIsolatedQARunner struct{}

func (fixtureIsolatedQARunner) RunScenario(ctx context.Context, profile Profile, repo, artifactDir string, sc QAScenario) (QAScenarioResult, error) {
	if err := sc.Validate(); err != nil {
		return QAScenarioResult{}, err
	}
	if err := os.MkdirAll(artifactDir, privateDirMode); err != nil {
		return QAScenarioResult{}, err
	}
	// Verify container args and credential-free env can be constructed cleanly.
	if _, err := qaContainerArgs(sc, repo, artifactDir, "test-qa-container"); err != nil {
		return QAScenarioResult{}, err
	}
	env := qaSandboxEnv(profile)
	for _, e := range env {
		if strings.HasPrefix(e, "GITHUB_TOKEN=") || strings.HasPrefix(e, "JIRA_API_TOKEN=") || strings.HasPrefix(e, "ANTHROPIC_API_KEY=") {
			return QAScenarioResult{}, os.ErrInvalid
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sc.TargetURL, nil)
	if err != nil {
		return QAScenarioResult{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return QAScenarioResult{}, err
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return QAScenarioResult{}, err
	}
	body := string(bodyBytes)

	elements := map[string]bool{
		"#app-ready": strings.Contains(body, `id="app-ready"`) || strings.Contains(body, `"status":"ok"`),
	}
	assertions, passed := evaluateDeterministicAssertions(sc.Assertions, resp.StatusCode, body, 0, elements)

	traceData := []byte("GET " + sc.TargetURL + "\nAuthorization: Bearer secret-token-123456\n" + body)
	traceArt, err := captureQAArtifact("trace", "trace.log", filepath.Join(artifactDir, "trace.log"), traceData, sc.effectiveMaxArtifactBytes(), sc.RedactPatterns)
	if err != nil {
		return QAScenarioResult{}, err
	}
	shotData := []byte("<svg><text>fixture snapshot</text></svg>")
	shotArt, err := captureQAArtifact("screenshot", "screen.svg", filepath.Join(artifactDir, "screen.svg"), shotData, sc.effectiveMaxArtifactBytes(), sc.RedactPatterns)
	if err != nil {
		return QAScenarioResult{}, err
	}

	return QAScenarioResult{
		Scenario:           sc.Name,
		Passed:             passed,
		VisualAdvisoryOnly: true,
		NetworkMode:        sc.effectiveNetworkMode(),
		ContainerImage:     sc.effectiveImage(),
		DurationMS:         12,
		Assertions:         assertions,
		Artifacts:          []QAArtifact{traceArt, shotArt},
		Summary:            "fixture QA scenario completed",
	}, nil
}

func TestQAScenarioValidation(t *testing.T) {
	valid := QAScenario{
		Name:        "smoke-home",
		Enabled:     true,
		NetworkMode: "none",
		TargetURL:   "http://127.0.0.1:8080/health",
		Actions:     []QAAction{{Type: "navigate", Value: "/health"}},
		Assertions:  []QAAssertion{{Kind: "status", Expected: "200"}},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid scenario rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*QAScenario)
	}{
		{"bad name", func(s *QAScenario) { s.Name = "../bad" }},
		{"open network", func(s *QAScenario) { s.NetworkMode = "open" }},
		{"allowlist on none", func(s *QAScenario) { s.Allowlist = []string{"example.com"} }},
		{"proxy missing allowlist", func(s *QAScenario) { s.NetworkMode = "proxy-allowlist" }},
		{"remote url on closed network", func(s *QAScenario) { s.TargetURL = "https://example.com" }},
		{"empty assertions", func(s *QAScenario) { s.Assertions = nil }},
		{"bad action type", func(s *QAScenario) { s.Actions = []QAAction{{Type: "eval"}} }},
		{"timeout too large", func(s *QAScenario) { s.TimeoutSeconds = 9999 }},
		{"artifact bytes too small", func(s *QAScenario) { s.MaxArtifactBytes = 10 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid
			tc.mutate(&s)
			if err := s.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestQAContainerArgsAndZeroCredentials(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_supersecret123456")
	t.Setenv("GH_TOKEN", "ghp_anothersecret1234")
	t.Setenv("JIRA_API_TOKEN", "ATATTsupersecret1234")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret1234567890")
	t.Setenv("SM_BUDGET", "99")

	env := qaSandboxEnv(defaultProfile("pi"))
	for _, kv := range env {
		for _, forbidden := range []string{"GITHUB_TOKEN=", "GH_TOKEN=", "JIRA_API_TOKEN=", "ANTHROPIC_API_KEY=", "SM_"} {
			if strings.HasPrefix(kv, forbidden) {
				t.Fatalf("qaSandboxEnv leaked %q", kv)
			}
		}
	}

	sc := QAScenario{
		Name:        "ui-smoke",
		Enabled:     true,
		Image:       "agent-sm-qa:v1",
		NetworkMode: "closed",
		TargetURL:   "http://127.0.0.1:3000/",
		Assertions:  []QAAssertion{{Kind: "status", Expected: "200"}},
	}
	args, err := qaContainerArgs(sc, "/tmp/repo", "/tmp/qa-art", "qa-box")
	if err != nil {
		t.Fatalf("qaContainerArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"--network=none", "--cap-drop=ALL", "--read-only", "/tmp/repo:/work:ro", "/tmp/qa-art:/qa-artifacts:rw", "agent-sm-qa:v1"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("container args missing %q: %s", want, joined)
		}
	}
}

func TestQAFixtureScenarioSmokeAndArtifactCapture(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_shouldnotleak123456")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "service": "fixture"})
	}))
	defer srv.Close()

	dir := t.TempDir()
	prof := defaultProfile("pi")
	prof.Checks = []string{"go vet ./..."}
	prof.QAScenarios = []QAScenario{
		{
			Name:             "fixture-smoke",
			Enabled:          true,
			NetworkMode:      "none",
			TargetURL:        srv.URL,
			MaxArtifactBytes: 2048,
			Assertions: []QAAssertion{
				{Kind: "status", Expected: "200"},
				{Kind: "json_field", Target: "status", Expected: "ok"},
				{Kind: "element_exists", Target: "#app-ready", Expected: "true"},
			},
		},
	}
	if err := prof.validate(); err != nil {
		t.Fatalf("profile validate: %v", err)
	}

	results, ok := runQAScenarios(context.Background(), prof, dir, dir, fixtureIsolatedQARunner{})
	if !ok || len(results) != 1 {
		t.Fatalf("expected 1 passing QA result, got ok=%v results=%+v", ok, results)
	}
	res := results[0]
	if res.CanAutoMerge() {
		t.Fatal("QA scenario result must never authorize auto-merge")
	}
	if !res.VisualAdvisoryOnly {
		t.Fatal("expected VisualAdvisoryOnly=true")
	}
	if len(res.Artifacts) != 2 {
		t.Fatalf("expected trace + screenshot artifacts, got %d", len(res.Artifacts))
	}
	traceBytes, err := os.ReadFile(res.Artifacts[0].Path)
	if err != nil {
		t.Fatalf("read trace artifact: %v", err)
	}
	if strings.Contains(string(traceBytes), "secret-token-123456") || !strings.Contains(string(traceBytes), "[REDACTED]") {
		t.Fatalf("expected Bearer token to be redacted in trace artifact: %q", string(traceBytes))
	}
	evidence := FormatQAEvidenceForReview(results)
	if !strings.Contains(evidence, "Visual Advisory Only") || !strings.Contains(evidence, "auto_merge=false") {
		t.Fatalf("unexpected review evidence formatting: %s", evidence)
	}
}

func TestCaptureQAArtifactSizeCap(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("A", 4096)
	art, err := captureQAArtifact("trace", "big.log", filepath.Join(dir, "big.log"), []byte(big), 1024, nil)
	if err != nil {
		t.Fatalf("captureQAArtifact: %v", err)
	}
	if !art.Truncated || art.Bytes > 1024 {
		t.Fatalf("expected truncated artifact <= 1024 bytes, got %+v", art)
	}
}
