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

func TestQAContainerArgsProxyAllowlistAndDriverCheck(t *testing.T) {
	sc := QAScenario{
		Name:        "proxy-smoke",
		Enabled:     true,
		NetworkMode: "proxy-allowlist",
		ProxyURL:    "http://127.0.0.1:3128",
		Allowlist:   []string{"api.example.com"},
		FixtureCmd:  "echo seed",
		StartCmd:    "echo serve",
		TargetURL:   "https://api.example.com/health",
		Assertions:  []QAAssertion{{Kind: "status", Expected: "200"}},
	}
	args, err := qaContainerArgs(sc, "/tmp/repo", "/tmp/qa-art", "qa-proxy")
	if err != nil {
		t.Fatalf("qaContainerArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--network=none") {
		t.Fatalf("proxy-allowlist must not pass --network=none: %s", joined)
	}
	for _, want := range []string{
		"HTTP_PROXY=http://127.0.0.1:3128",
		"HTTPS_PROXY=http://127.0.0.1:3128",
		"QA_NETWORK_ALLOWLIST=api.example.com",
		"command -v agent-sm-qa-driver",
		"exit 127",
		"echo seed",
		"echo serve",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("proxy-allowlist args missing %q: %s", want, joined)
		}
	}
}

func TestContainerCheckArgsRewritesMountsAndFiltersSecrets(t *testing.T) {
	args := containerCheckArgs("/host/repo", "agent-sm-pi", "chk-1", "go test ./...",
		"SM_CHECK_RESULTS=/host/results",
		"SM_SCRATCH=/host/scratch",
		"FOO=bar",
		"GITHUB_TOKEN=secret",
		"API_KEY=secret",
		"MY_SECRET=secret",
	)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-v /host/results:/check-results:rw",
		"-e SM_CHECK_RESULTS=/check-results",
		"-v /host/scratch:/scratch:rw",
		"-e SM_SCRATCH=/scratch",
		"-e FOO=bar",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("containerCheckArgs missing %q: %s", want, joined)
		}
	}
	for _, forbidden := range []string{"SM_CHECK_RESULTS=/host/results", "SM_SCRATCH=/host/scratch", "GITHUB_TOKEN", "API_KEY", "MY_SECRET"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("containerCheckArgs leaked %q: %s", forbidden, joined)
		}
	}
}

func TestFinalizeQAScenarioResultEvaluatesAssertions(t *testing.T) {
	sc := QAScenario{
		Name:        "assert-wire",
		Enabled:     true,
		NetworkMode: "none",
		TargetURL:   "http://127.0.0.1:8080/",
		Assertions: []QAAssertion{
			{Kind: "status", Expected: "200"},
			{Kind: "json_field", Target: "ok", Expected: "true"},
			{Kind: "element_exists", Target: "#ready", Expected: "true"},
			{Kind: "exit_code", Expected: "0"},
		},
	}

	// Passing results.json
	dirPass := t.TempDir()
	writeFile(t, filepath.Join(dirPass, "results.json"), `{"status_code":200,"body":"{\"ok\":true}","exit_code":0,"elements":{"#ready":true}}`, 0o600)
	res, err := finalizeQAScenarioResult(sc, dirPass, []byte("log"), nil, 25)
	if err != nil || !res.Passed || len(res.Assertions) != 4 {
		t.Fatalf("expected passing result with 4 assertions, got res=%+v err=%v", res, err)
	}

	// Failing assertion in results.json even with nil container error
	dirFail := t.TempDir()
	writeFile(t, filepath.Join(dirFail, "results.json"), `{"status_code":500,"body":"{\"ok\":false}","exit_code":0,"elements":{}}`, 0o600)
	resFail, err := finalizeQAScenarioResult(sc, dirFail, []byte("log"), nil, 25)
	if err != nil || resFail.Passed || len(resFail.Assertions) != 4 {
		t.Fatalf("expected failing assertions with nil runErr, got res=%+v err=%v", resFail, err)
	}

	// Missing results.json falls back to output + exit code
	scFallback := QAScenario{
		Name:        "fallback",
		Enabled:     true,
		NetworkMode: "none",
		TargetURL:   "http://127.0.0.1:8080/",
		Assertions: []QAAssertion{
			{Kind: "exit_code", Expected: "0"},
			{Kind: "text_contains", Expected: "hello world"},
		},
	}
	resFB, err := finalizeQAScenarioResult(scFallback, t.TempDir(), []byte("hello world\n"), nil, 10)
	if err != nil || !resFB.Passed || len(resFB.Assertions) != 2 {
		t.Fatalf("expected fallback assertions to pass, got res=%+v err=%v", resFB, err)
	}
}
